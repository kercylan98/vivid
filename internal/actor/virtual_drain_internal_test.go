package actor

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/stretchr/testify/require"
)

func waitVirtualDrain(t *testing.T, s *System) {
	t.Helper()
	require.Eventually(t, func() bool {
		v := s.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.drain != nil
	}, time.Second, time.Millisecond)
}

func TestVirtualDrain_LocalQueueAndIndependentWaiters(t *testing.T) {
	var received atomic.Int32
	killed, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	s := newVirtualTestSystem(t, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch ctx.Message().(type) {
			case int:
				ctx.Reply(received.Add(1))
			case *vivid.OnKilled:
				close(killed)
				<-release
			}
		})
	}), vivid.VirtualActorOptions{})
	defer unblock()
	identity := s.Cluster().VirtualRef("worker", "one")
	require.NoError(t, s.Ask(identity, 0).Wait())
	m := waitVirtualMailbox(t, s.System, "one")
	m.Pause()
	var requests []vivid.Future[vivid.Message]
	for range 16 {
		requests = append(requests, s.Ask(identity, 1))
	}
	require.ErrorIs(t, s.drainVirtualActors(10*time.Millisecond), context.DeadlineExceeded)
	require.ErrorIs(t, s.Ask(identity, 2).Wait(), vivid.ErrorVirtualActorsDraining)
	s.Tell(m.ctx.ref, 3) // 保留的物理引用不能绕过排空后的业务准入。
	drained := make(chan error, 1)
	go func() { drained <- s.drainVirtualActors(0) }()
	m.Resume()
	for i, request := range requests {
		result, err := request.Result()
		require.NoError(t, err)
		require.EqualValues(t, i+2, result)
	}
	receiveRetryResult(t, killed)
	select {
	case <-drained:
		t.Fatal("自身 OnKilled 尚未结束时不能报告排空完成")
	default:
	}
	unblock()
	require.NoError(t, receiveRetryResult(t, drained))
	require.EqualValues(t, 17, received.Load())
	require.NoError(t, s.drainVirtualActors(time.Second))
	require.ErrorIs(t, s.Ask(s.Cluster().VirtualRef("worker", "new"), 1).Wait(), vivid.ErrorVirtualActorsDraining)
	ordinary, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			ctx.Reply(1)
		}
	}))
	require.NoError(t, err)
	require.NoError(t, s.Ask(ordinary, 1).Wait(), "普通 Actor 的创建与通信保持可用")
}

func TestVirtualDrain_AcceptedCreationAndFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(strconv.FormatBool(fail), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			var provided atomic.Int32
			s := newVirtualTestSystem(t, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
				if provided.Add(1) == 1 {
					close(entered)
					<-release
				}
				if fail {
					panic("provider failed")
				}
				return vivid.ActorFN(virtualReply)
			}), vivid.VirtualActorOptions{ActivationConcurrency: 1})
			defer unblock()
			first := s.Ask(s.Cluster().VirtualRef("worker", "one"), 1)
			receiveRetryResult(t, entered)
			second := s.Ask(s.Cluster().VirtualRef("worker", "two"), 2)
			drained := make(chan error, 1)
			go func() { drained <- s.drainVirtualActors(3 * time.Second) }()
			waitVirtualDrain(t, s.System)
			require.ErrorIs(t, s.Ask(s.Cluster().VirtualRef("worker", "three"), 3).Wait(), vivid.ErrorVirtualActorsDraining)
			unblock()
			if fail {
				require.ErrorIs(t, first.Wait(), vivid.ErrorActorSpawnFailed)
				require.ErrorIs(t, second.Wait(), vivid.ErrorActorSpawnFailed)
				require.ErrorIs(t, receiveRetryResult(t, drained), vivid.ErrorActorSpawnFailed)
			} else {
				require.NoError(t, first.Wait())
				require.NoError(t, second.Wait())
				require.NoError(t, receiveRetryResult(t, drained))
			}
			require.EqualValues(t, 2, provided.Load(), "排空保留已接纳的本地业务，不创建后来的身份")
		})
	}
}

func TestVirtualDrain_StopInterruptsPausedMailbox(t *testing.T) {
	require.ErrorIs(t, NewSystem().drainVirtualActors(time.Second), vivid.ErrorActorSystemNotStarted)
	s := publicVirtualSystem(t, admissionSystemAddress(t), recoveryProvider())
	identity := s.Cluster().VirtualRef("worker", "one")
	require.NoError(t, s.Ask(identity, s.Ref()).Wait())
	m := waitVirtualMailbox(t, s, "one")
	m.Pause()
	drained := make(chan error, 1)
	go func() { drained <- s.drainVirtualActors(0) }()
	waitVirtualDrain(t, s)
	require.NoError(t, s.Stop(3*time.Second))
	require.ErrorIs(t, receiveRetryResult(t, drained), vivid.ErrorActorSystemStopped)
	require.ErrorIs(t, s.drainVirtualActors(time.Second), vivid.ErrorActorSystemStopped)
}

func TestVirtualDrain_LateAdmissionCannotDeliver(t *testing.T) {
	var hold atomic.Bool
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	s, backend := newControlledRouteSystem(t, 8, func(ctx context.Context, _ clusterstore.VirtualOwnership) error {
		if hold.Load() {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	defer unblock()
	require.NoError(t, s.Ask(s.Cluster().VirtualRef("worker", "one"), 1).Wait())
	hold.Store(true)
	first := routeAsk(s, backend, "one")
	receiveRetryResult(t, entered)
	second := routeAsk(s, backend, "one")
	ref, _ := NewRef(s.Ref().GetAddress(), virtualDeliveryPath)
	activation := s.Ask(ref, &virtual.ActivationRequest{Group: backend.group, Owner: backend.owner.InstanceID,
		Kind: "worker", Name: "waiting", Timeout: time.Second}, 3*time.Second)
	require.Eventually(t, func() bool {
		v := s.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		entry := v.entries[virtualKey{"worker", "waiting"}]
		return entry != nil && !entry.creating && len(entry.activating) == 1
	}, time.Second, time.Millisecond)
	drained := make(chan error, 1)
	go func() { drained <- s.drainVirtualActors(3 * time.Second) }()
	waitVirtualDrain(t, s)
	response, err := activation.Result()
	require.NoError(t, err)
	require.Equal(t, virtual.ActivationUnavailable, response.(*virtual.ActivationResult).Status)
	select {
	case <-drained:
		t.Fatal("在途准入复核尚未退出时不能完成排空")
	default:
	}
	unblock()
	routeResult(t, first, virtual.DeliveryUnavailable)
	routeResult(t, second, virtual.DeliveryUnavailable)
	require.NoError(t, receiveRetryResult(t, drained))
	v := s.virtualCoordinator
	v.mu.Lock()
	defer v.mu.Unlock()
	require.Zero(t, v.pending)
	require.Zero(t, v.running)
	require.Empty(t, v.entries)
	require.Empty(t, v.checking)
	require.Empty(t, v.waiting)
}

func TestVirtualDrain_TCPQueueReleaseAndNewOwner(t *testing.T) {
	address, target := admissionSystemAddress(t), admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	// 排空节点同时托管协调服务；成功后仍可发送逻辑请求并查询归属。
	owner := publicVirtualSystem(t, address, testCoordinationOption(o), recoveryProvider(),
		testVirtualRoutingOption(virtualClusterTestOptions{FirstCandidates: map[string]string{"worker": address}, GossipInterval: 50 * time.Millisecond}))
	waitCoordinationLeader(t, owner)
	next := publicVirtualSystem(t, target, recoveryProvider(), testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members, GossipInterval: 50 * time.Millisecond}))
	first := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{
		GroupID: o.GroupID, Members: o.Members, FirstCandidates: map[string]string{"worker": address}, RoutingConcurrency: 32, GossipInterval: 50 * time.Millisecond,
	}))
	// 下一入口在调用方显式配置；已有归属仍指向旧所有者，不需要热改配置。
	caller := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{
		GroupID: o.GroupID, Members: o.Members, FirstCandidates: map[string]string{"worker": target}, GossipInterval: 50 * time.Millisecond,
	}))
	waitVirtualControlReady(t, owner, next, first, caller)
	identity := first.Cluster().VirtualRef("worker", "one")
	require.NoError(t, first.Ask(identity, first.Ref(), 3*time.Second).Wait())
	require.NoError(t, caller.Ask(identity, caller.Ref(), 3*time.Second).Wait())
	before, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	m := waitVirtualMailbox(t, owner, "one")
	m.Pause()
	var requests []vivid.Future[vivid.Message]
	for range 8 {
		requests = append(requests, first.Ask(identity, first.Ref(), 3*time.Second))
	}
	require.Eventually(t, func() bool {
		v := owner.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		return m.pending == 8
	}, time.Second, time.Millisecond)
	drained := make(chan error, 1)
	go func() { drained <- owner.drainVirtualActors(3 * time.Second) }()
	waitVirtualDrain(t, owner)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client := caller.virtualCoordinator.cluster.client
	_, err = client.discover(ctx, address, "worker")
	require.ErrorIs(t, err, errVirtualActivationNotReady)
	_, err = client.activate(ctx, virtualKey{"worker", "one"},
		clusterstore.VirtualOwner{Address: before.OwnerAddress, InstanceID: before.OwnerInstanceID}, before.Generation)
	require.ErrorIs(t, err, errVirtualActivationNotReady)
	require.Error(t, caller.Ask(identity, caller.Ref(), time.Second).Wait(), "归属释放前不能改派或重发")
	m.Resume()
	for _, request := range requests {
		result, err := request.Result()
		require.NoError(t, err)
		require.Equal(t, address, result.(vivid.ActorRef).GetAddress())
	}
	require.NoError(t, receiveRetryResult(t, drained))
	absent, err := owner.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.False(t, absent.Exists, "排空成功须等待已提交归属释放")
	result, err := caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, target, result.(vivid.ActorRef).GetAddress())
	after, err := owner.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Greater(t, after.Generation, before.Generation)
	require.NotEqual(t, before.OwnerInstanceID, after.OwnerInstanceID)
	result, err = owner.Ask(identity, owner.Ref(), 3*time.Second).Result()
	require.NoError(t, err, "本节点排空不关闭发送端路由")
	require.Equal(t, target, result.(vivid.ActorRef).GetAddress())
	require.NoError(t, owner.drainVirtualActors(time.Second))
}

func TestVirtualDrain_TCPLostReleaseReply(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	control := publicVirtualSystem(t, address, testCoordinationOption(o))
	waitCoordinationLeader(t, control)
	var hold atomic.Bool
	var writes atomic.Int32
	held := make(chan probeRequest, 1)
	owner := NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}), vivid.WithActorSystemRemoting(admissionSystemAddress(t)), recoveryProvider(),
		testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members, Timeout: 200 * time.Millisecond}))
	owner.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: owner.remotingEnvelopHandler, hold: func(p probeRequest) bool {
		if response, ok := p.message.(*clusterstore.RaftControlResponse); ok && hold.Load() && response.Operation == clusterstore.RaftControlExecute {
			writes.Add(1)
			held <- p
			return true
		}
		return false
	}}
	require.NoError(t, owner.Start())
	t.Cleanup(func() { require.NoError(t, owner.Stop(3*time.Second)) })
	client := owner.virtualCoordinator.cluster.client
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := client.activate(ctx, virtualKey{"worker", "one"}, client.currentOwner(), 0)
	require.NoError(t, err)
	hold.Store(true)
	drained := make(chan error, 1)
	go func() { drained <- owner.drainVirtualActors(3 * time.Second) }()
	receiveRetryResult(t, held)
	err = receiveRetryResult(t, drained)
	require.ErrorIs(t, err, vivid.ErrorVirtualOutcomeUnknown)
	require.True(t, errors.Is(owner.drainVirtualActors(time.Second), vivid.ErrorVirtualOutcomeUnknown))
	require.EqualValues(t, 1, writes.Load(), "重复等待不能重发未知释放")
	hold.Store(false)
	after, err := owner.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.False(t, after.Exists, "未知回执并不代表删除尚未提交")
	owner.virtualCoordinator.mu.Lock()
	defer owner.virtualCoordinator.mu.Unlock()
	require.Empty(t, owner.virtualCoordinator.entries)
}
