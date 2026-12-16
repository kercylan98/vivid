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
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/messages"
	"github.com/stretchr/testify/require"
)

func newExecutionTestSystem(t *testing.T, validate func(context.Context, clusterstore.VirtualOwnership) error, provider vivid.VirtualActorProvider, concurrency int, timeout time.Duration) *System {
	t.Helper()
	owner, err := clusterstore.NewVirtualOwner("owner.example:9000")
	require.NoError(t, err)
	backend := &ownershipTestBackend{
		claimFn: func(_ context.Context, key virtualKey) (clusterstore.VirtualOwnership, error) {
			return clusterstore.VirtualOwnership{Kind: key.kind, Name: key.name, Owner: owner, Generation: 1}, nil
		},
		validateFn: validate,
		releaseFn:  func(context.Context, clusterstore.VirtualOwnership) error { return nil },
	}
	return newOwnedVirtualSystem(t, backend, timeout, provider, vivid.VirtualActorOptions{IdleTimeout: time.Hour, ActivationConcurrency: concurrency})
}

func TestOwnedVirtual_ExecutionRejectsQueuedSources(t *testing.T) {
	for _, source := range []string{"physical", "self", "timer", "stash", "system"} {
		t.Run(source, func(t *testing.T) {
			var conflict atomic.Bool
			var executed atomic.Int32
			finished := make(chan struct{}, 1)
			held, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			s := newExecutionTestSystem(t, func(context.Context, clusterstore.VirtualOwnership) error {
				if conflict.Load() {
					return clusterstore.ErrVirtualOwnershipConflict
				}
				return nil
			}, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
				prepared := false
				return vivid.ActorFN(func(ctx vivid.ActorContext) {
					switch ctx.Message() {
					case 1:
						ctx.Reply(ctx.Ref())
					case "prepare":
						if prepared {
							executed.Add(1)
							return
						}
						prepared = true
						ctx.(*Context).mailbox.Pause()
						switch source {
						case "self":
							ctx.Tell(ctx.Ref(), "late")
						case "timer":
							_, err := ctx.Scheduler().Once(ctx.Ref(), 0, "late")
							if err != nil {
								panic(err)
							}
						case "stash":
							ctx.Stash()
							ctx.Unstash()
						}
						ctx.Reply(true)
						if source == "system" {
							close(held)
							<-release
						}
					case "late":
						executed.Add(1)
					default:
						if message, ok := ctx.Message().(*vivid.OnKilled); ok && message.Ref == ctx.Ref() {
							finished <- struct{}{}
						}
					}
				})
			}), 2, time.Second)
			physical, err := s.Ask(s.Cluster().VirtualRef("worker", "one"), 1).Result()
			require.NoError(t, err)
			m := waitVirtualMailbox(t, s, "one")
			require.NoError(t, s.Ask(physical.(vivid.ActorRef), "prepare").Wait())
			var pending vivid.Future[vivid.Message]
			switch source {
			case "physical":
				pending = s.Ask(physical.(vivid.ActorRef), "late")
			case "system":
				receiveRetryResult(t, held)
				s.AdvancedTell(true, physical.(vivid.ActorRef), "late")
			default:
				require.Eventually(t, func() bool {
					m.coordinator.mu.Lock()
					defer m.coordinator.mu.Unlock()
					return m.pending == 1
				}, time.Second, time.Millisecond, "到期或自投递已进入普通队列")
			}
			conflict.Store(true)
			unblock()
			m.Resume()
			if pending != nil {
				require.ErrorIs(t, pending.Wait(), vivid.ErrorVirtualOwnershipConflict)
			}
			receiveRetryResult(t, finished)
			require.Zero(t, executed.Load(), "已入队及系统标记都不能绕过执行复核")
			require.Eventually(t, func() bool {
				v := s.virtualCoordinator
				v.mu.Lock()
				defer v.mu.Unlock()
				return m.pending == 0 && v.entries[m.entry.key] == nil
			}, time.Second, time.Millisecond)
		})
	}
}

func TestOwnedVirtual_ExecutionTemporaryFailureAndCleanup(t *testing.T) {
	var unavailable atomic.Bool
	var executed atomic.Int32
	killed := make(chan struct{}, 1)
	checking := make(chan struct{}, 2)
	s := newExecutionTestSystem(t, func(ctx context.Context, _ clusterstore.VirtualOwnership) error {
		if unavailable.Load() {
			checking <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			if _, ok := ctx.Message().(int); ok {
				executed.Add(1)
				ctx.Reply(ctx.Ref())
			}
			if _, ok := ctx.Message().(*vivid.OnKill); ok {
				killed <- struct{}{}
			}
		})
	}), 1, 50*time.Millisecond)
	ref, err := s.Ask(s.Cluster().VirtualRef("worker", "one"), 1).Result()
	require.NoError(t, err)
	m := waitVirtualMailbox(t, s, "one")
	unavailable.Store(true)
	require.ErrorIs(t, s.Ask(ref.(vivid.ActorRef), 2).Wait(), vivid.ErrorVirtualRouteUnavailable)
	receiveRetryResult(t, checking)
	require.EqualValues(t, 1, executed.Load())
	require.Empty(t, killed, "失去多数派不能推断已失权")
	unavailable.Store(false)
	require.NoError(t, s.Ask(ref.(vivid.ActorRef), 3).Wait())
	require.Same(t, m, waitVirtualMailbox(t, s, "one"))
	unavailable.Store(true)
	blocked := s.Ask(ref.(vivid.ActorRef), 4)
	receiveRetryResult(t, checking)
	s.Kill(ref.(vivid.ActorRef), false)
	receiveRetryResult(t, killed)
	require.ErrorIs(t, blocked.Wait(), vivid.ErrorVirtualRouteUnavailable)
	require.NoError(t, s.Stop(time.Second), "查询到期后终止不再等待多数派")
}

func TestOwnedVirtual_ExecutionConcurrencyAndLateSuccess(t *testing.T) {
	const count, concurrency = 6, 2
	var enabled atomic.Bool
	var active, peak atomic.Int32
	entered, resume := make(chan struct{}, count), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	defer unblock()
	s := newExecutionTestSystem(t, func(ctx context.Context, _ clusterstore.VirtualOwnership) error {
		if !enabled.Load() {
			return nil
		}
		current := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); current > old; old = peak.Load() {
			if peak.CompareAndSwap(old, current) {
				break
			}
		}
		entered <- struct{}{}
		<-resume // 模拟后端迟到成功，消费端仍须检查总预算。
		return nil
	}, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return vivid.ActorFN(virtualReply) }), concurrency, 60*time.Millisecond)
	var refs []vivid.ActorRef
	for i := range count {
		result, err := s.Ask(s.Cluster().VirtualRef("worker", fmt.Sprint(i)), 1).Result()
		require.NoError(t, err)
		refs = append(refs, result.(vivid.ActorRef))
	}
	enabled.Store(true)
	var pending []vivid.Future[vivid.Message]
	for _, ref := range refs {
		pending = append(pending, s.Ask(ref, 2))
	}
	for range concurrency {
		receiveRetryResult(t, entered)
	}
	require.EqualValues(t, concurrency, peak.Load())
	// 先等待未取得额度的消息按自身预算失败，证明排队不会无限等待。
	failed := 0
	require.Eventually(t, func() bool {
		failed = 0
		for _, request := range pending {
			if request.(*future.Future[vivid.Message]).IsCompleted() {
				failed++
			}
		}
		return failed == count-concurrency
	}, time.Second, time.Millisecond)
	unblock()
	for _, request := range pending {
		require.ErrorIs(t, request.Wait(), vivid.ErrorVirtualRouteUnavailable)
	}
	require.EqualValues(t, concurrency, peak.Load())
	enabled.Store(false)
	for _, ref := range refs {
		require.NoError(t, s.Ask(ref, 3).Wait())
	}
}

func TestOwnedVirtual_ExecutionLateRouteFence(t *testing.T) {
	var block atomic.Bool
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	defer unblock()
	s := newExecutionTestSystem(t, func(context.Context, clusterstore.VirtualOwnership) error {
		if block.CompareAndSwap(true, false) {
			close(entered)
			<-resume
		}
		return nil
	}, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return vivid.ActorFN(virtualReply) }), 1, time.Second)
	ref, err := s.Ask(s.Cluster().VirtualRef("worker", "one"), 1).Result()
	require.NoError(t, err)
	m := waitVirtualMailbox(t, s, "one")
	block.Store(true)
	pending := s.Ask(ref.(vivid.ActorRef), 2)
	receiveRetryResult(t, entered)
	m.coordinator.mu.Lock()
	m.fenced, m.closing = true, true // 模拟并行远程准入已确认失权。
	m.coordinator.mu.Unlock()
	unblock()
	require.ErrorIs(t, pending.Wait(), vivid.ErrorVirtualOwnershipConflict, "迟到成功不能解除已经确认的失权")
	s.Kill(ref.(vivid.ActorRef), false)
	require.NoError(t, s.Stop(time.Second))
}

func TestOwnedVirtual_ExecutionControlDoesNotRequireQuorum(t *testing.T) {
	s, _ := newControlledRouteSystem(t, 4, func(context.Context, clusterstore.VirtualOwnership) error { return nil })
	ref, err := s.Ask(s.Cluster().VirtualRef("worker", "one"), 1).Result()
	require.NoError(t, err)
	m := waitVirtualMailbox(t, s, "one")
	backend := s.virtualCoordinator.gate.backend.(*routingTestBackend).virtualOwnershipBackend.(*ownershipTestBackend)
	backend.validateFn = func(context.Context, clusterstore.VirtualOwnership) error {
		t.Error("控制消息不应查询归属")
		return context.Canceled
	}
	s.AdvancedTell(true, ref.(vivid.ActorRef), &messages.NoneArgsCommandMessage{Command: messages.CommandPauseMailbox})
	s.AdvancedTell(true, ref.(vivid.ActorRef), &messages.NoneArgsCommandMessage{Command: messages.CommandResumeMailbox})
	require.NoError(t, s.Ask(ref.(vivid.ActorRef), new(messages.PingMessage)).Wait())
	require.False(t, m.IsPaused())
	require.NoError(t, s.Stop(time.Second))
}

func TestOwnedVirtual_ExecutionRejectsUnconfirmedLaunch(t *testing.T) {
	var checks, launches atomic.Int32
	finished := make(chan struct{}, 1)
	s := newExecutionTestSystem(t, func(context.Context, clusterstore.VirtualOwnership) error {
		if checks.Add(1) >= 3 {
			return context.DeadlineExceeded
		}
		return nil
	}, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			if _, ok := ctx.Message().(*vivid.OnLaunch); ok {
				launches.Add(1)
			}
			if message, ok := ctx.Message().(*vivid.OnKilled); ok && message.Ref == ctx.Ref() {
				finished <- struct{}{}
			}
		})
	}), 1, time.Second)
	s.Tell(s.Cluster().VirtualRef("worker", "one"), 1)
	receiveRetryResult(t, finished)
	require.Zero(t, launches.Load(), "启动执行前无法复核归属时不得执行业务启动回调")
	require.NoError(t, s.Stop(time.Second))
}

func TestOwnedVirtual_ExecutionKeepsPhaseCleanupButRejectsRestart(t *testing.T) {
	var conflict atomic.Bool
	var providers atomic.Int32
	completed, started, finished := make(chan struct{}), make(chan struct{}, 1), make(chan struct{}, 1)
	var once sync.Once
	complete := func() { once.Do(func() { close(completed) }) }
	defer complete()
	s := newExecutionTestSystem(t, func(context.Context, clusterstore.VirtualOwnership) error {
		if conflict.Load() {
			return clusterstore.ErrVirtualOwnershipConflict
		}
		return nil
	}, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		providers.Add(1)
		behavior := vivid.Behavior(func(ctx vivid.ActorContext) {
			switch message := ctx.Message().(type) {
			case int:
				ctx.Reply(ctx.Ref())
			case *vivid.OnKill:
				started <- struct{}{}
			case *vivid.OnKilled:
				if message.Ref == ctx.Ref() {
					finished <- struct{}{}
				}
			case string:
				complete()
				ctx.Reply(true)
			}
		})
		return vivid.NewPrelaunchActor(func(ctx vivid.PrelaunchContext) error { return ctx.WithPhaseKill(completed, time.Second, behavior) }, vivid.ActorFN(behavior))
	}), 1, time.Second)
	ref, err := s.Ask(s.Cluster().VirtualRef("worker", "one"), 1).Result()
	require.NoError(t, err)
	conflict.Store(true)
	require.ErrorIs(t, s.Ask(ref.(vivid.ActorRef), 2).Wait(), vivid.ErrorVirtualOwnershipConflict)
	receiveRetryResult(t, started)
	s.AdvancedTell(true, ref.(vivid.ActorRef), &RestartMessage{Reason: "late restart"})
	require.NoError(t, s.ask(true, ref.(vivid.ActorRef), "finish").Wait(), "失权后的多阶段收尾仍可通过系统消息完成")
	receiveRetryResult(t, finished)
	require.EqualValues(t, 1, providers.Load(), "失权的 killing 实例不能再次重启")
	require.NoError(t, s.Stop(time.Second))
}
