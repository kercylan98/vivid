package actor

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

type ownershipRecoveryTestBackend struct {
	*ownershipTestBackend
	reclaimFn func(context.Context, clusterstore.VirtualOwnership) (clusterstore.VirtualOwnership, error)
}

func (b *ownershipRecoveryTestBackend) reclaim(ctx context.Context, previous clusterstore.VirtualOwnership) (clusterstore.VirtualOwnership, error) {
	return b.reclaimFn(ctx, previous)
}

func waitOwnershipRecovery(t *testing.T, system *System, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		v := system.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		entry := v.entries[virtualKey{"worker", name}]
		return v.running == 0 && entry != nil && entry.mailbox == nil && entry.ownership != nil && entry.ownership.recovering
	}, time.Second, time.Millisecond, "未知结果应保留无存活实例的恢复登记")
}

func TestOwnedVirtual_UnknownOwnershipRecoversOnlyOnNewRequest(t *testing.T) {
	for _, operation := range []string{"claim", "release"} {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/applied=%t", operation, applied), func(t *testing.T) {
				owner, err := clusterstore.NewVirtualOwner("owner.example:9000")
				require.NoError(t, err)
				var mu sync.Mutex
				var current clusterstore.VirtualOwnership
				var generation uint64
				var claims, releases, providers, reclaims atomic.Int32
				entered, proceed := make(chan struct{}, 1), make(chan struct{})
				var once sync.Once
				unblock := func() { once.Do(func() { close(proceed) }) }
				defer unblock()
				backend := &ownershipRecoveryTestBackend{ownershipTestBackend: &ownershipTestBackend{}}
				backend.claimFn = func(_ context.Context, key virtualKey) (clusterstore.VirtualOwnership, error) {
					mu.Lock()
					defer mu.Unlock()
					generation++
					value := clusterstore.VirtualOwnership{Kind: key.kind, Name: key.name, Owner: owner, Generation: generation}
					if claims.Add(1) == 1 && operation == "claim" {
						if applied {
							current = value
						}
						value.Generation = 0 // 仅保存操作身份，不授予实例运行资格。
						return value, clusterstore.ErrRaftOutcomeUnknown
					}
					current = value
					return value, nil
				}
				backend.validateFn = func(_ context.Context, value clusterstore.VirtualOwnership) error {
					mu.Lock()
					defer mu.Unlock()
					if value != current {
						return clusterstore.ErrVirtualOwnershipConflict
					}
					return nil
				}
				backend.releaseFn = func(_ context.Context, value clusterstore.VirtualOwnership) error {
					mu.Lock()
					defer mu.Unlock()
					if releases.Add(1) == 1 && operation == "release" {
						if applied {
							current = clusterstore.VirtualOwnership{}
						}
						return clusterstore.ErrRaftOutcomeUnknown
					}
					if value != current {
						return clusterstore.ErrVirtualOwnershipConflict
					}
					current = clusterstore.VirtualOwnership{}
					return nil
				}
				backend.reclaimFn = func(ctx context.Context, previous clusterstore.VirtualOwnership) (clusterstore.VirtualOwnership, error) {
					reclaims.Add(1)
					entered <- struct{}{}
					select {
					case <-proceed:
					case <-ctx.Done():
						return clusterstore.VirtualOwnership{}, ctx.Err()
					}
					mu.Lock()
					defer mu.Unlock()
					if current.Generation != 0 && (current.Kind != previous.Kind || current.Name != previous.Name || previous.Generation != 0 && current != previous) {
						return clusterstore.VirtualOwnership{}, clusterstore.ErrVirtualOwnershipConflict
					}
					generation++
					current = clusterstore.VirtualOwnership{Kind: previous.Kind, Name: previous.Name, Owner: owner, Generation: generation}
					return current, nil
				}
				system := newOwnedVirtualSystem(t, backend, time.Second, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
					providers.Add(1)
					return vivid.ActorFN(virtualReply)
				}), vivid.VirtualActorOptions{IdleTimeout: time.Hour, ActivationLimit: 1})
				ref := system.Cluster().VirtualRef("worker", "one")
				var old *virtualMailbox
				if operation == "claim" {
					require.ErrorIs(t, system.Ask(ref, 1).Wait(), clusterstore.ErrRaftOutcomeUnknown)
				} else {
					require.NoError(t, system.Ask(ref, 1).Wait())
					old = waitVirtualMailbox(t, system, "one")
					expireVirtualMailbox(old)
				}
				waitOwnershipRecovery(t, system, "one")
				require.ErrorIs(t, system.Ask(system.Cluster().VirtualRef("worker", "two"), 1).Wait(), vivid.ErrorVirtualActivationLimitReached, "待恢复证据仍占用身份额度")
				before := providers.Load()
				require.EqualValues(t, 1, claims.Load())
				require.Zero(t, reclaims.Load(), "不能自动重放未知操作或恢复业务")
				pending := system.Ask(ref, 2, 2*time.Second)
				receiveRetryResult(t, entered)
				require.Equal(t, before, providers.Load(), "恢复确认前不得执行 Provider")
				unblock()
				require.NoError(t, pending.Wait())
				next := waitVirtualMailbox(t, system, "one")
				require.Greater(t, next.generation, uint64(1), "恢复必须使用新代次")
				require.Equal(t, before+1, providers.Load())
				require.EqualValues(t, 1, reclaims.Load())
				if old != nil {
					old.release()
					require.Error(t, system.Ask(old.ctx.ref, 3).Wait(), "旧实例不能重新执行")
				}
				mu.Lock()
				remaining := current
				mu.Unlock()
				require.Equal(t, next.generation, remaining.Generation, "旧清理不得删除新归属")
			})
		}
	}
}

func TestOwnedVirtual_StopClearsRecoveryEvidence(t *testing.T) {
	for _, inflight := range []bool{false, true} {
		t.Run(fmt.Sprint(inflight), func(t *testing.T) {
			owner, err := clusterstore.NewVirtualOwner("owner.example:9000")
			require.NoError(t, err)
			entered := make(chan struct{}, 1)
			var providers, reclaims atomic.Int32
			backend := &ownershipRecoveryTestBackend{ownershipTestBackend: &ownershipTestBackend{
				claimFn: func(_ context.Context, key virtualKey) (clusterstore.VirtualOwnership, error) {
					return clusterstore.VirtualOwnership{Kind: key.kind, Name: key.name, Owner: owner}, clusterstore.ErrRaftOutcomeUnknown
				},
				validateFn: func(context.Context, clusterstore.VirtualOwnership) error { return nil },
				releaseFn:  func(context.Context, clusterstore.VirtualOwnership) error { return nil },
			}, reclaimFn: func(ctx context.Context, _ clusterstore.VirtualOwnership) (clusterstore.VirtualOwnership, error) {
				reclaims.Add(1)
				entered <- struct{}{}
				<-ctx.Done()
				return clusterstore.VirtualOwnership{}, ctx.Err()
			}}
			system := newOwnedVirtualSystem(t, backend, time.Second, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
				providers.Add(1)
				return vivid.ActorFN(virtualReply)
			}), vivid.VirtualActorOptions{})
			ref := system.Cluster().VirtualRef("worker", "one")
			require.ErrorIs(t, system.Ask(ref, 1).Wait(), clusterstore.ErrRaftOutcomeUnknown)
			waitOwnershipRecovery(t, system, "one")
			var pending vivid.Future[vivid.Message]
			if inflight {
				pending = system.Ask(ref, 2)
				receiveRetryResult(t, entered)
			}
			require.NoError(t, system.Stop(2*time.Second))
			if pending != nil {
				require.ErrorIs(t, pending.Wait(), vivid.ErrorActorSystemStopped)
			}
			require.Zero(t, providers.Load())
			require.EqualValues(t, map[bool]int{false: 0, true: 1}[inflight], reclaims.Load())
			v := system.virtualCoordinator
			v.mu.Lock()
			remaining, running, waiting := len(v.entries), v.running, len(v.waiting)
			v.mu.Unlock()
			require.Zero(t, remaining)
			require.Zero(t, running)
			require.Zero(t, waiting)
			select {
			case <-v.gate.done:
			default:
				t.Fatal("恢复任务阻止了最终关闭")
			}
		})
	}
}

func TestVirtualOwnership_ReclaimChecksCommittedOwnership(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	client := newOwnershipClient(t, n, leader)
	other := newOwnershipClient(t, n, leader)
	for _, state := range []string{"present", "absent", "unknown_claim", "new_owner", "new_generation"} {
		t.Run(state, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			key := virtualKey{"worker", state}
			previous, err := client.claim(ctx, key)
			require.NoError(t, err)
			witness := previous
			current := previous
			switch state {
			case "absent", "new_owner", "new_generation":
				require.NoError(t, client.release(ctx, previous))
				if state == "new_owner" {
					current, err = other.claim(ctx, key)
				} else if state == "new_generation" {
					current, err = client.claim(ctx, key)
				}
				require.NoError(t, err)
			case "unknown_claim":
				witness.Generation = 0
			}
			next, err := client.reclaim(ctx, witness)
			if state == "new_owner" || state == "new_generation" {
				require.ErrorIs(t, err, clusterstore.ErrVirtualOwnershipConflict)
				found, exists, err := client.lookup(ctx, key)
				require.NoError(t, err)
				require.True(t, exists)
				require.Equal(t, current, found, "恢复不能删除已迁移的归属")
				return
			}
			require.NoError(t, err)
			require.Equal(t, previous.Owner, next.Owner)
			require.Greater(t, next.Generation, previous.Generation)
			require.ErrorIs(t, client.validate(ctx, previous), clusterstore.ErrVirtualOwnershipConflict)
			require.NoError(t, client.validate(ctx, next))
		})
	}
}

func TestOwnedVirtual_DrainReportsUnresolvedOwnership(t *testing.T) {
	owner, err := clusterstore.NewVirtualOwner("owner.example:9000")
	require.NoError(t, err)
	var reclaims atomic.Int32
	backend := &ownershipRecoveryTestBackend{ownershipTestBackend: &ownershipTestBackend{
		claimFn: func(_ context.Context, key virtualKey) (clusterstore.VirtualOwnership, error) {
			return clusterstore.VirtualOwnership{Kind: key.kind, Name: key.name, Owner: owner}, clusterstore.ErrRaftOutcomeUnknown
		},
	}, reclaimFn: func(context.Context, clusterstore.VirtualOwnership) (clusterstore.VirtualOwnership, error) {
		reclaims.Add(1)
		return clusterstore.VirtualOwnership{}, nil
	}}
	system := newOwnedVirtualSystem(t, backend, time.Second, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.ActorFN(virtualReply)
	}), vivid.VirtualActorOptions{})
	require.ErrorIs(t, system.Ask(system.Cluster().VirtualRef("worker", "one"), 1).Wait(), clusterstore.ErrRaftOutcomeUnknown)
	waitOwnershipRecovery(t, system, "one")
	require.ErrorIs(t, system.drainVirtualActors(time.Second), vivid.ErrorVirtualOutcomeUnknown)
	require.Zero(t, reclaims.Load(), "排空不能隐式创建新实例")
	require.NoError(t, system.Stop(time.Second))
}
