package actor

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

type activationContextObservation struct {
	activation vivid.VirtualActorActivation
	virtual    bool
	phase      string
	ref        vivid.ActorRef
}

func observeActivation(ctx vivid.ActorContext, phase string) activationContextObservation {
	activation, virtual := ctx.VirtualActivation()
	return activationContextObservation{activation: activation, virtual: virtual, phase: phase, ref: ctx.Ref()}
}

func TestVirtualActivationContext_LocalIdentityAndOrdinaryChildren(t *testing.T) {
	launched := make(chan activationContextObservation, 4)
	system := newVirtualTestSystem(t, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch ctx.Message().(type) {
			case *vivid.OnLaunch:
				launched <- observeActivation(ctx, "launch")
			case int:
				ctx.Reply(observeActivation(ctx, "message"))
			case string:
				child, err := ctx.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
					if _, ok := ctx.Message().(int); ok {
						ctx.Reply(observeActivation(ctx, "child"))
					}
				}))
				if err != nil {
					ctx.Reply(err)
					return
				}
				ctx.Reply(child)
			}
		})
	}), vivid.VirtualActorOptions{IdleTimeout: time.Hour})
	identity := system.Cluster().VirtualRef("worker", "订单/a%中")
	result, err := system.Ask(identity, 1).Result()
	require.NoError(t, err)
	first := result.(activationContextObservation)
	expected := vivid.VirtualActorActivation{Kind: "worker", Name: "订单/a%中"}
	require.True(t, first.virtual)
	require.Equal(t, expected, first.activation)
	require.Equal(t, expected, receiveRetryResult(t, launched).activation)
	first.activation.Name = "changed"
	result, err = system.Ask(identity, 1).Result()
	require.NoError(t, err)
	require.Equal(t, expected, result.(activationContextObservation).activation, "调用方修改值副本不影响激活")
	result, err = system.Ask(identity, "child").Result()
	require.NoError(t, err)
	child := result.(vivid.ActorRef)
	result, err = system.Ask(child, 1).Result()
	require.NoError(t, err)
	require.False(t, result.(activationContextObservation).virtual, "普通子级不继承父级的虚拟归属")
	require.Zero(t, result.(activationContextObservation).activation)
	ordinary, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			ctx.Reply(observeActivation(ctx, "ordinary"))
		}
	}))
	require.NoError(t, err)
	result, err = system.Ask(ordinary, 1).Result()
	require.NoError(t, err)
	require.False(t, result.(activationContextObservation).virtual)
	require.Zero(t, result.(activationContextObservation).activation)
}

// activationFencedStore 模拟业务存储在同一原子操作内比较代次并写入数据。
// 只供测试使用，不代替外部存储的事务、持久化或消息去重。
type activationFencedStore struct {
	mu       sync.Mutex
	versions map[vivid.VirtualActorActivation]uint64
	values   map[vivid.VirtualActorActivation]string
}

func (s *activationFencedStore) write(activation vivid.VirtualActorActivation, value string) bool {
	if activation.ClusterName == "" || activation.Generation == 0 {
		return false
	}
	key := activation
	key.Generation = 0
	s.mu.Lock()
	defer s.mu.Unlock()
	if activation.Generation < s.versions[key] {
		return false
	}
	s.versions[key], s.values[key] = activation.Generation, value
	return true
}

func TestVirtualActivationContext_TCPGenerationAndDelayedFencedWrite(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	observed := make(chan activationContextObservation, 16)
	var providers atomic.Int32
	owner := publicVirtualSystem(t, address, testCoordinationOption(o),
		testVirtualRoutingOption(virtualClusterTestOptions{GossipInterval: 50 * time.Millisecond}),
		vivid.WithActorSystemVirtualActorOptions(vivid.VirtualActorOptions{IdleTimeout: time.Hour}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
			providers.Add(1)
			return vivid.ActorFN(func(ctx vivid.ActorContext) {
				switch ctx.Message().(type) {
				case *vivid.OnLaunch:
					observed <- observeActivation(ctx, "launch")
				case *vivid.OnKill:
					observed <- observeActivation(ctx, "kill")
				case *vivid.OnKilled:
					observed <- observeActivation(ctx, "killed")
				case *Ref:
					observed <- observeActivation(ctx, "message")
					ctx.Reply(ctx.Ref())
				}
			})
		})))
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{
		GroupID: o.GroupID, Members: o.Members, FirstCandidates: map[string]string{"worker": address}, GossipInterval: 50 * time.Millisecond,
	}))
	waitVirtualControlReady(t, owner, caller)
	identity := caller.Cluster().VirtualRef("worker", "one")
	firstRef, err := caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	first := receiveRetryResult(t, observed)
	require.Equal(t, "launch", first.phase)
	require.True(t, first.virtual)
	require.Equal(t, vivid.VirtualActorActivation{ClusterName: o.GroupID, Kind: "worker", Name: "one", Generation: first.activation.Generation, Group: caller.virtualCoordinator.cluster.client.control.group}, first.activation)
	require.NotZero(t, first.activation.Group)
	require.Positive(t, first.activation.Generation)
	require.Equal(t, first.activation, receiveRetryResult(t, observed).activation)
	// 对照真实协调存储，代次不能取自 Provider 次数、本地计数或 Leader 任期。
	record, err := owner.Ask(owner.coordinationRef, clusterstore.RaftRuntimeLocalGet{Key: "virtual:worker/one"}, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, record.(clusterstore.RaftRuntimeRecord).Revision, first.activation.Generation)
	store := &activationFencedStore{versions: make(map[vivid.VirtualActorActivation]uint64), values: make(map[vivid.VirtualActorActivation]string)}
	require.True(t, store.write(first.activation, "first"))
	// 任务保存值副本后延迟完成，不保存或跨线程使用 ActorContext。
	release, delayed := make(chan struct{}), make(chan bool, 1)
	t.Cleanup(func() { close(release) })
	go func(saved vivid.VirtualActorActivation) {
		<-release
		delayed <- store.write(saved, "late old write")
	}(first.activation)
	owner.AdvancedTell(true, firstRef.(vivid.ActorRef), &RestartMessage{Reason: "activation metadata"})
	for _, phase := range []string{"kill", "killed", "launch"} {
		observation := receiveRetryResult(t, observed)
		require.Equal(t, phase, observation.phase)
		require.Equal(t, first.activation, observation.activation, "原地重启不重新取得归属")
	}
	_, err = caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, first.activation, receiveRetryResult(t, observed).activation)
	// 使用真实空闲钝化，等待归属释放后重新激活，而不是手动修改测试代次。
	expireVirtualMailbox(waitVirtualMailbox(t, owner, "one"))
	for _, phase := range []string{"kill", "killed"} {
		observation := receiveRetryResult(t, observed)
		require.Equal(t, phase, observation.phase)
		require.Equal(t, first.activation, observation.activation)
	}
	require.Eventually(t, func() bool {
		v := owner.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.entries[virtualKey{"worker", "one"}] == nil
	}, 3*time.Second, time.Millisecond)
	secondRef, err := caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	second := receiveRetryResult(t, observed)
	require.Equal(t, "launch", second.phase)
	require.Greater(t, second.activation.Generation, first.activation.Generation)
	require.Equal(t, second.activation, receiveRetryResult(t, observed).activation)
	require.False(t, firstRef.(vivid.ActorRef).Equals(secondRef.(vivid.ActorRef)))
	require.EqualValues(t, 3, providers.Load(), "首次、原地重启和钝化后激活各创建一次业务实例")
	require.True(t, store.write(second.activation, "new"))
	release <- struct{}{}
	require.False(t, receiveRetryResult(t, delayed), "新代次登记后原子拒绝旧任务写入")
	key := second.activation
	key.Generation = 0
	require.Equal(t, "new", store.values[key])
	require.Equal(t, second.activation.Generation, store.versions[key])
	// 内部 CAS 模拟归属已被重新分配；旧物理实例仍存活时也不能读到新代次。
	replacementOwner, err := clusterstore.NewVirtualOwner(address)
	require.NoError(t, err)
	openOwnershipSession(t, owner, owner.coordinationRef, replacementOwner)
	change, err := clusterstore.ClaimVirtualOwnership("worker", "one", replacementOwner, second.activation.Generation)
	require.NoError(t, err)
	result, err := owner.Ask(owner.coordinationRef, change.Request(time.Second), time.Second).Result()
	require.NoError(t, err)
	replacement, err := change.Result(result.(clusterstore.RaftRuntimeExecution))
	require.NoError(t, err)
	newActivation := second.activation
	newActivation.Generation = replacement.Generation
	require.True(t, store.write(newActivation, "replacement"))
	_, err = caller.Ask(secondRef.(vivid.ActorRef), caller.Ref(), 3*time.Second).Result()
	require.ErrorIs(t, err, vivid.ErrorVirtualOwnershipConflict, "物理引用也须在执行前确认原代次")
	require.False(t, store.write(second.activation, "stale physical write"))
	for _, phase := range []string{"kill", "killed"} {
		observation := receiveRetryResult(t, observed)
		require.Equal(t, phase, observation.phase)
		require.Equal(t, second.activation, observation.activation)
	}
	require.Eventually(t, func() bool {
		v := owner.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.entries[virtualKey{"worker", "one"}] == nil
	}, 3*time.Second, time.Millisecond)
	record, err = owner.Ask(owner.coordinationRef, clusterstore.RaftRuntimeLocalGet{Key: "virtual:worker/one"}, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, replacement.Generation, record.(clusterstore.RaftRuntimeRecord).Revision, "旧实例收尾不能释放新归属")
	change, err = replacement.Release()
	require.NoError(t, err)
	result, err = owner.Ask(owner.coordinationRef, change.Request(time.Second), time.Second).Result()
	require.NoError(t, err)
	_, err = change.Result(result.(clusterstore.RaftRuntimeExecution))
	require.NoError(t, err)
	require.Equal(t, "replacement", store.values[key])
}
