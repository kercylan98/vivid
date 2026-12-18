package actor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

type snapshotWorker struct {
	data       []byte
	save       vivid.VirtualStateSaver
	restoreErr error
	onRestore  func()
}

func (w *snapshotWorker) OnRestoreVirtualState(data []byte, save vivid.VirtualStateSaver) error {
	w.data, w.save = data, save
	if w.onRestore != nil {
		w.onRestore()
	}
	return w.restoreErr
}

func (w *snapshotWorker) OnReceive(ctx vivid.ActorContext) {
	switch message := ctx.Message().(type) {
	case *Ref:
		ctx.Reply(ctx.Ref())
	case func(*snapshotWorker):
		message(w)
		ctx.Reply(true)
	}
}

func TestVirtualState_TCPPartitionRestoresAndFencesInFlightWrite(t *testing.T) {
	n, members := newFailoverNetwork(t)
	options := virtualClusterTestOptions{GroupID: "runtime", Members: members, Timeout: 2 * time.Second, HeartbeatInterval: 200 * time.Millisecond, FailureTimeout: time.Second}
	provider := vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return new(snapshotWorker) })
	a := newFailoverSystem(t, n, 4, options, provider)
	b := newFailoverSystem(t, n, 5, options, provider)
	caller := newFailoverSystem(t, n, 6, options, nil)
	// 宿主会话按需创建；先让两端开始续约，再单独演练分区接管与状态恢复。
	require.NoError(t, a.virtualCoordinator.cluster.client.session.ensure(context.Background()))
	require.NoError(t, b.virtualCoordinator.cluster.client.session.ensure(context.Background()))
	waitPlacementMembers(t, caller, a.Ref().GetAddress(), b.Ref().GetAddress())
	ref := caller.Cluster().VirtualRef("worker", "one")
	initial, err := caller.Ask(ref, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	physical := initial.(vivid.ActorRef)
	old, next, id := a, b, uint64(4)
	if physical.GetAddress() == b.Ref().GetAddress() {
		old, next, id = b, a, 5
	}
	saved, late := make(chan error, 1), make(chan error, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	inFlight := old.Ask(physical, func(w *snapshotWorker) {
		saved <- w.save([]byte("committed"))
		<-release
		late <- w.save([]byte("stale"))
	}, 12*time.Second)
	require.NoError(t, receiveRetryResult(t, saved))
	client := caller.virtualCoordinator.cluster.client
	oldOwner := old.virtualCoordinator.cluster.client.currentOwner()
	nextOwner := next.virtualCoordinator.cluster.client.currentOwner()
	n.partition(id)
	partitioned := time.Now()
	var replacement vivid.ActorRef
	attempt := 0
	require.Eventually(t, func() bool {
		attempt++
		started := time.Now()
		value, err := caller.Ask(ref, caller.Ref(), 3*time.Second).Result()
		if err != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			ownership, exists, lookupErr := client.lookup(ctx, virtualKey{"worker", "one"})
			previous, previousExists, previousErr := client.readSession(ctx, oldOwner)
			current, currentExists, currentErr := client.readSession(ctx, nextOwner)
			var observation virtualSessionObservation
			client.observations.mu.Lock()
			if element := client.observations.entries[oldOwner.InstanceID]; element != nil {
				observation = element.Value.(virtualSessionObservation)
			}
			client.observations.mu.Unlock()
			var observedFor time.Duration
			if !observation.since.IsZero() {
				observedFor = time.Since(observation.since)
			}
			t.Logf("takeover attempt=%d elapsed=%v askDuration=%v ask=%v ownership=%+v exists=%v lookup=%v oldSession=%+v exists=%v err=%v observedRevision=%d observedFor=%v nextSession=%+v exists=%v err=%v nextOwner=%+v nextFenced=%v", attempt, time.Since(partitioned), time.Since(started), err, ownership, exists, lookupErr, previous, previousExists, previousErr, observation.revision, observedFor, current, currentExists, currentErr, next.virtualCoordinator.cluster.client.currentOwner(), next.virtualCoordinator.cluster.client.session.fenced.Load())
			return false
		}
		replacement = value.(vivid.ActorRef)
		return replacement.GetAddress() == next.Ref().GetAddress()
	}, 10*time.Second, 40*time.Millisecond)
	restored := make(chan string, 1)
	require.NoError(t, next.Ask(replacement, func(w *snapshotWorker) { restored <- string(w.data) }, 2*time.Second).Wait())
	require.Equal(t, "committed", <-restored)
	// 接管方尚未修改版本，此时旧回调只能由归属校验拦截。
	n.partition()
	// 恢复连接不代表旧节点的控制链路已可读，先确认多数派读取，再放行唯一的迟到保存。
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		response, err := old.virtualCoordinator.cluster.client.control.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "restored-ready")
		return err == nil && response.Record().Err == nil
	}, 5*time.Second, 20*time.Millisecond)
	unblock()
	require.ErrorIs(t, receiveRetryResult(t, late), vivid.ErrorVirtualStateConflict)
	require.NoError(t, inFlight.Wait())
	require.NoError(t, next.Ask(replacement, func(w *snapshotWorker) { saved <- w.save([]byte("next")) }, 2*time.Second).Wait())
	require.NoError(t, <-saved)
}

func TestVirtualState_RejectsLocalActivation(t *testing.T) {
	v := new(virtualCoordinator)
	_, err := v.restoreVirtualState(new(virtualActivation), new(snapshotWorker))
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
}

func waitStateRetired(t *testing.T, system *System) {
	t.Helper()
	v := system.virtualCoordinator
	require.Eventually(t, func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return len(v.entries) == 0
	}, 3*time.Second, 10*time.Millisecond)
}

func TestVirtualState_RestartAndPassivation(t *testing.T) {
	// 此处只验证实例生命周期与状态恢复，使用单投票真实 WAL 排除无关的跨节点竞选。
	config := clusterstore.RaftConfig{GroupID: "runtime", NodeID: 1, Voters: []uint64{1}}
	n := newRaftRuntimeConfiguration(t, false, nil, config)
	leader := n.leader(t, 1)
	owner, err := clusterstore.NewVirtualOwner("owner.example:9000")
	require.NoError(t, err)
	client, err := newVirtualOwnershipClient(n.systems[leader], config, n.refs, owner)
	require.NoError(t, err)
	require.NoError(t, client.session.ensure(context.Background()))
	unsupported := errors.New("unsupported snapshot")
	var broken atomic.Bool
	restored := make(chan *snapshotWorker, 4)
	provider := vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		w := new(snapshotWorker)
		if broken.Load() {
			w.restoreErr = unsupported
		}
		w.onRestore = func() { restored <- w }
		return w
	})
	s := newOwnedVirtualSystem(t, client, time.Second, provider, vivid.VirtualActorOptions{IdleTimeout: time.Hour})
	ref := s.Cluster().VirtualRef("worker", "one")
	invoke := func(fn func(*snapshotWorker)) error { return s.Ask(ref, fn, 3*time.Second).Wait() }
	var saveErr error
	require.NoError(t, invoke(func(w *snapshotWorker) { saveErr = w.save([]byte("one")) }))
	require.NoError(t, saveErr)
	first := receiveRetryResult(t, restored)
	require.Nil(t, first.data)
	original, exists := n.ownership(t, leader, "worker", "one")
	require.True(t, exists)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "recover state"})
	second := receiveRetryResult(t, restored)
	require.Equal(t, "one", string(second.data))
	require.ErrorIs(t, first.save([]byte("old")), vivid.ErrorVirtualStateConflict)
	require.NoError(t, invoke(func(w *snapshotWorker) { saveErr = w.save([]byte("two")) }))
	require.NoError(t, saveErr)
	current, exists := n.ownership(t, leader, "worker", "one")
	require.True(t, exists)
	require.Equal(t, original, current)
	expireVirtualMailbox(waitVirtualMailbox(t, s, "one"))
	waitStateRetired(t, s)
	require.ErrorIs(t, second.save(nil), vivid.ErrorVirtualStateConflict)
	require.NoError(t, invoke(func(*snapshotWorker) {}))
	third := receiveRetryResult(t, restored)
	require.Equal(t, "two", string(third.data))
	current, exists = n.ownership(t, leader, "worker", "one")
	require.True(t, exists)
	require.Greater(t, current.Generation, original.Generation)
	broken.Store(true)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "invalid snapshot"})
	receiveRetryResult(t, restored)
	waitStateRetired(t, s)
	require.ErrorIs(t, third.save(nil), vivid.ErrorVirtualStateConflict)
	var called atomic.Bool
	require.ErrorIs(t, invoke(func(*snapshotWorker) { called.Store(true) }), unsupported, "须实际到达快照恢复失败，不能把领取或读取失败当成钩子验证")
	require.False(t, called.Load())
	waitStateRetired(t, s)
	receiveRetryResult(t, restored)
	broken.Store(false)
	require.NoError(t, invoke(func(*snapshotWorker) {}))
	require.Equal(t, "two", string(receiveRetryResult(t, restored).data))
}

func TestVirtualState_UnknownCommitRetiresInstance(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	replies := make(chan probeRequest, 2)
	var holding atomic.Bool
	var writes atomic.Int32
	remote := newRemoteControlSystem(t, n, func(p probeRequest) bool {
		response, ok := p.message.(*clusterstore.RaftControlResponse)
		if ok && response.Operation == clusterstore.RaftControlExecute && holding.Load() {
			writes.Add(1)
			replies <- p
			return true
		}
		return false
	})
	client := remoteOwnershipClient(t, remote, n)
	// 仅丢失状态提交回执，测试期间不触发续约。
	client.session.interval, client.session.failureTimeout = time.Minute, 5*time.Minute
	// 正常激活与保存共用生命周期预算；故障由已提交回执后的取消触发，不用短超时覆盖真实 WAL 初始化。
	s := newOwnedVirtualSystem(t, client, 3*time.Second, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return new(snapshotWorker) }), vivid.VirtualActorOptions{IdleTimeout: time.Hour})
	ref := s.Cluster().VirtualRef("worker", "one")
	require.NoError(t, s.Ask(ref, func(*snapshotWorker) {}, 3*time.Second).Wait())
	state := waitVirtualMailbox(t, s, "one").state
	state.mu.Lock()
	ctx, cancel := context.WithCancel(state.ctx)
	state.ctx = ctx
	state.mu.Unlock()
	defer cancel()
	var unknown, second error
	inFlight := s.Ask(ref, func(w *snapshotWorker) {
		holding.Store(true)
		unknown = w.save([]byte("charged"))
		second = w.save([]byte("again"))
		holding.Store(false)
	}, 3*time.Second)
	late := receiveRetryResult(t, replies)
	response := late.message.(*clusterstore.RaftControlResponse)
	require.NoError(t, response.Err())
	require.True(t, response.Applied, "必须先确认状态已提交且回执被截获，再结束本次保存等待")
	cancel()
	require.NoError(t, inFlight.Wait())
	require.ErrorIs(t, unknown, vivid.ErrorVirtualOutcomeUnknown)
	require.ErrorIs(t, unknown, context.Canceled, "未知结果必须来自截获回执后的显式取消")
	require.ErrorIs(t, second, vivid.ErrorVirtualStateConflict)
	require.EqualValues(t, 1, writes.Load(), "未知提交不能自动重发，失效实例不能再次保存")
	waitStateRetired(t, s)
	// 迟到成功回执不能恢复旧实例的保存授权。
	handler := remote.remotingEnvelopHandler.(*controlEnvelopHandler)
	require.NoError(t, handler.NetworkEnvelopHandler.HandleRemotingEnvelop(late.system, late.sender, late.receiver, late.message))
	require.ErrorIs(t, state.save([]byte("late")), vivid.ErrorVirtualStateConflict)
	var restored string
	require.NoError(t, s.Ask(ref, func(w *snapshotWorker) { restored = string(w.data) }, 3*time.Second).Wait())
	require.Equal(t, "charged", restored)
}
