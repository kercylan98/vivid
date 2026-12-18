package actor

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

type controlEnvelopHandler struct {
	remoting.NetworkEnvelopHandler
	hold func(probeRequest) bool
}

func (h *controlEnvelopHandler) HandleRemotingEnvelop(system bool, sender, receiver string, message any) error {
	request := probeRequest{system, sender, receiver, message}
	if h.hold != nil && h.hold(request) {
		return nil
	}
	return h.NetworkEnvelopHandler.HandleRemotingEnvelop(system, sender, receiver, message)
}

// newRemoteControlSystem 使用第四个真实 TCP 系统；同样通过代理参与分区，不借用 Raft 节点的本地入口。
func newRemoteControlSystem(t *testing.T, n *raftRuntimeNetwork, hold func(probeRequest) bool, prepare ...func(*System)) *System {
	t.Helper()
	return newRemoteControlSystemAt(t, n, 4, hold, prepare...)
}

func newRemoteControlSystemAt(t *testing.T, n *raftRuntimeNetwork, id uint64, hold func(probeRequest) bool, prepare ...func(*System)) *System {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	backend := admissionSystemAddress(t)
	n.mu.Lock()
	n.addresses[listener.Addr().String()] = id
	n.listeners = append(n.listeners, listener)
	n.mu.Unlock()
	n.wg.Add(1)
	go n.proxy(listener, backend, id)
	system := NewSystem(vivid.WithActorSystemRemoting(backend, listener.Addr().String()),
		vivid.WithActorSystemRemotingOption(vivid.WithActorSystemRemotingReconnect(2, 20*time.Millisecond, 40*time.Millisecond, 2, false)),
		vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))))
	system.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: system.remotingEnvelopHandler, hold: hold}
	for _, configure := range prepare {
		configure(system)
	}
	require.NoError(t, system.Start())
	t.Cleanup(func() {
		if !system.requestsStopped() {
			require.NoError(t, system.Stop(3*time.Second))
		}
	})
	return system
}

func remoteOwnershipClient(t *testing.T, system *System, n *raftRuntimeNetwork) *virtualOwnershipClient {
	t.Helper()
	owner, err := clusterstore.NewVirtualOwner(system.Ref().GetAddress())
	require.NoError(t, err)
	client, err := newVirtualOwnershipClient(system, clusterstore.RaftConfig{GroupID: "runtime", NodeID: 1, Voters: []uint64{1, 2, 3}}, n.refs, owner)
	require.NoError(t, err)
	return client
}

func TestRaftControl_RemoteOwnershipSurvivesLeaderChange(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	old := n.leader(t, 1, 2, 3)
	system := newRemoteControlSystem(t, n, nil)
	client := remoteOwnershipClient(t, system, n)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, err := client.claim(ctx, virtualKey{"worker", "one"})
	require.NoError(t, err)
	require.NoError(t, client.validate(ctx, first))
	require.Equal(t, old, client.control.leader.Load())
	cancel()
	n.partition(old)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != old {
			majority = append(majority, id)
		}
	}
	leader := n.leader(t, majority...)
	// 选主等待属于故障准备，后续独立请求使用完整的原有五秒预算。
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 已缓存旧 Leader 的客户端先定位，旧入口不可达时可安全联络其他成员。
	require.NoError(t, client.validate(ctx, first))
	require.Equal(t, leader, client.control.leader.Load())
	require.NoError(t, client.release(ctx, first))
	next, err := client.claim(ctx, virtualKey{"worker", "one"})
	require.NoError(t, err)
	require.Greater(t, next.Generation, first.Generation)
	require.ErrorIs(t, client.release(ctx, first), clusterstore.ErrVirtualOwnershipConflict)
	require.NoError(t, client.validate(ctx, next))
	require.NoError(t, client.release(ctx, next))
	n.partition()
}

func TestRaftControl_ValidationUsesOneRead(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	var enabled atomic.Bool
	var validations, other atomic.Int32
	system := newRemoteControlSystem(t, n, func(request probeRequest) bool {
		if response, ok := request.message.(*clusterstore.RaftControlResponse); ok && enabled.Load() {
			if response.Operation == clusterstore.RaftControlValidate {
				validations.Add(1)
			} else {
				other.Add(1)
			}
		}
		return false
	})
	client := remoteOwnershipClient(t, system, n)
	client.session.interval = time.Hour
	ownership, err := client.claim(context.Background(), virtualKey{"worker", "one"})
	require.NoError(t, err)
	enabled.Store(true)
	require.NoError(t, client.validate(context.Background(), ownership))
	require.EqualValues(t, 1, validations.Load())
	require.Zero(t, other.Load(), "归属复核不再单独定位或读取会话")
	wrong := ownership
	wrong.Generation++
	require.ErrorIs(t, client.validate(context.Background(), wrong), clusterstore.ErrVirtualOwnershipConflict)
	require.EqualValues(t, 2, validations.Load())
}

func TestRaftControl_RemoteLostWriteReplyIsNotRetried(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	replies := make(chan probeRequest, 2)
	var writes atomic.Int32
	var enabled atomic.Bool
	system := newRemoteControlSystem(t, n, func(request probeRequest) bool {
		if response, ok := request.message.(*clusterstore.RaftControlResponse); ok && response.Operation == clusterstore.RaftControlExecute && enabled.Load() {
			writes.Add(1)
			replies <- request
			return true
		}
		return false
	})
	client := remoteOwnershipClient(t, system, n)
	client.session.interval = time.Hour // 拦截业务回执期间不混入周期续约。
	require.NoError(t, client.session.ensure(context.Background()))
	// 未知领取只返回本次操作身份；零代次不能作为实例运行或释放归属的授权。
	witness := clusterstore.VirtualOwnership{Kind: "worker", Name: "one", Owner: client.currentOwner()}
	enabled.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		ownership, err := client.claim(ctx, virtualKey{"worker", "one"})
		if ownership != witness {
			result <- clusterstore.ErrInvalidVirtualOwnership
			return
		}
		result <- err
	}()
	late := receiveRetryResult(t, replies)
	response := late.message.(*clusterstore.RaftControlResponse)
	require.NoError(t, response.Err())
	require.True(t, response.Applied, "远端已提交，但客户端尚未收到回执")
	cancel() // 实际成功回执被保留后才结束等待，不让正常提交消耗短故障窗口。
	require.ErrorIs(t, receiveRetryResult(t, result), clusterstore.ErrRaftOutcomeUnknown)
	require.EqualValues(t, 1, writes.Load())
	n.committed(t, response.Index, 1, 2, 3)
	require.Equal(t, response.Index, n.status(t, leader).LastIndex, "丢失回执后不能换节点重试 CAS")
	// 放行真实迟到回执；已结束等待不能因此创建业务实例或重新执行写入。
	handler := system.remotingEnvelopHandler.(*controlEnvelopHandler)
	require.NoError(t, handler.NetworkEnvelopHandler.HandleRemotingEnvelop(late.system, late.sender, late.receiver, late.message))
	current, exists := n.ownership(t, leader, "worker", "one")
	require.True(t, exists)
	require.Equal(t, response.Index, current.Generation)
	require.NoError(t, client.validate(context.Background(), current))
	require.EqualValues(t, 1, writes.Load())
}

func TestRaftControl_RemoteVirtualFailsClosedAndRecovers(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	var providers atomic.Int32
	var client *virtualOwnershipClient
	system := newRemoteControlSystem(t, n, nil, func(system *System) {
		owner, err := clusterstore.NewVirtualOwner(system.options.RemotingAdvertiseAddress)
		require.NoError(t, err)
		client, err = newVirtualOwnershipClient(system, clusterstore.RaftConfig{GroupID: "runtime", NodeID: 1, Voters: []uint64{1, 2, 3}}, n.refs, owner)
		require.NoError(t, err)
		// 激活包含会话初始化、归属提交及验证，不用短超时衡量恢复后的真实 TCP/WAL。
		require.NoError(t, system.virtualCoordinator.configureOwnership(client, 2*time.Second))
		system.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", virtualActorTestFactory(func(kind, name string) vivid.Actor {
			providers.Add(1)
			return vivid.ActorFN(virtualReply)
		}))}
	})
	n.partition(4)
	ref := system.Cluster().VirtualRef("worker", "one")
	require.Error(t, system.Ask(ref, 1, 3*time.Second).Wait())
	require.Zero(t, providers.Load(), "无法联络协调组时不能调用业务 Provider")
	n.partition()
	// 恢复代理可能使在途握手失效，先重新确认当前 Leader 与多数派，再检查客户端恢复。
	n.leader(t, 1, 2, 3)
	// 先确认客户端读取及托管会话均已恢复；先前激活启动的后台会话可能仍在完成失败的一轮。
	// 会话续约沿用自身恢复协议，不重发原业务；恢复后只发送唯一的新业务请求。
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		response, err := client.control.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "recovery-ready")
		return err == nil && response.Record().Err == nil && client.session.ensure(ctx) == nil
	}, 5*time.Second, 20*time.Millisecond)
	require.Zero(t, providers.Load(), "恢复网络不自动重试先前失败的激活")
	require.NoError(t, system.Ask(ref, 2, 3*time.Second).Wait(), "显式新请求可重新联络并激活")
	require.EqualValues(t, 1, providers.Load())
	require.NoError(t, system.Stop(2*time.Second))
}

func TestRaftControl_RejectsDifferentConfiguration(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	system := newRemoteControlSystem(t, n, nil)
	for _, config := range []clusterstore.RaftConfig{
		{GroupID: "another", NodeID: 1, Voters: []uint64{1, 2, 3}},
		{GroupID: "runtime", NodeID: 1, Version: 2, Voters: []uint64{1, 2, 3}},
		{GroupID: "runtime", NodeID: 1, Voters: []uint64{1, 2}},
	} {
		routes := make(map[uint64]vivid.ActorRef, len(config.Voters))
		for _, id := range config.Voters {
			routes[id] = n.refs[id]
		}
		client, err := newRaftControlClient(system, config, routes)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err = client.call(ctx, clusterstore.RaftControlExecute, clusterstore.Command{Operation: clusterstore.Put, Key: "wrong-group"}, "")
		cancel()
		require.ErrorIs(t, err, clusterstore.ErrInvalidRaftControl)
		require.False(t, n.get(t, leader, "wrong-group").Exists)
	}
}

func TestRaftControl_StaleLeaderHintRedirectsOnlyBeforeProposal(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	old := n.leader(t, 1, 2, 3)
	locations := make(chan probeRequest, 1)
	executions := make(chan *clusterstore.RaftControlResponse, 4)
	var enabled atomic.Bool
	var held atomic.Bool
	system := newRemoteControlSystem(t, n, func(request probeRequest) bool {
		if !enabled.Load() {
			return false
		}
		if response, ok := request.message.(*clusterstore.RaftControlResponse); ok && response.Operation == clusterstore.RaftControlExecute {
			executions <- response
		}
		if response, ok := request.message.(*clusterstore.RaftControlResponse); ok && response.Operation == clusterstore.RaftControlLocate && response.Role == clusterstore.RaftLeader && held.CompareAndSwap(false, true) {
			locations <- request
			return true
		}
		return false
	})
	client := remoteOwnershipClient(t, system, n)
	// 先完成会话初始化，避免把会话读取或续约的定位误当成业务写入定位。
	client.session.interval = time.Hour
	require.NoError(t, client.session.ensure(context.Background()))
	client.control.leader.Store(old)
	enabled.Store(true)
	// 定位回执被刻意保留到任期切换后，不让联络预算先于交错演练结束。
	client.control.contact = 4 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.claim(ctx, virtualKey{"worker", "stale"})
		result <- err
	}()
	late := receiveRetryResult(t, locations)
	require.Equal(t, old, late.message.(*clusterstore.RaftControlResponse).Node)
	n.partition(old)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != old {
			majority = append(majority, id)
		}
	}
	leader := n.leader(t, majority...)
	n.partition()
	require.Eventually(t, func() bool {
		current := n.status(t, leader)
		if current.Role != clusterstore.RaftLeader || current.Busy || current.Commit != current.LastIndex || current.Applied != current.Commit {
			return false
		}
		for id := uint64(1); id <= 3; id++ {
			if id == leader {
				continue
			}
			status := n.status(t, id)
			if status.Role != clusterstore.RaftFollower || status.Leader != leader || status.Term != current.Term || status.Busy || status.Commit != current.Commit || status.Applied != current.Commit {
				return false
			}
		}
		return true
	}, 2*time.Second, 10*time.Millisecond)
	handler := system.remotingEnvelopHandler.(*controlEnvelopHandler)
	require.NoError(t, handler.NetworkEnvelopHandler.HandleRemotingEnvelop(late.system, late.sender, late.receiver, late.message))
	require.NoError(t, receiveRetryResult(t, result), "旧定位不能授权写入，但明确的提案前拒绝可以安全更换入口")
	require.Len(t, executions, 2, "只允许旧入口明确拒绝及新入口的一次写入")
	rejected, applied := <-executions, <-executions
	require.Equal(t, old, rejected.Node)
	require.ErrorIs(t, rejected.Err(), clusterstore.ErrRaftNotLeader)
	require.Zero(t, rejected.Index, "旧入口没有提出日志才能安全重定位")
	require.Zero(t, rejected.Term)
	require.Equal(t, leader, applied.Node)
	require.NoError(t, applied.Err())
	require.True(t, applied.Applied)
	require.Equal(t, leader, client.control.leader.Load())
	current, exists := n.ownership(t, leader, "worker", "stale")
	require.True(t, exists)
	require.NoError(t, client.release(context.Background(), current))
}

func TestRaftControl_RemoteMinorityTimeoutAndStop(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	base := n.execute(t, leader, clusterstore.Command{Operation: clusterstore.Put, Key: "base", Value: []byte("committed")})
	require.NoError(t, base.Err)
	n.committed(t, base.Index, 1, 2, 3)
	system := newRemoteControlSystem(t, n, nil)
	client := remoteOwnershipClient(t, system, n)
	var isolated []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != leader {
			isolated = append(isolated, id)
		}
	}
	n.partition(isolated...)
	// 客户端仍可联系旧 Leader，但它无法联系多数派。外层等待留足时间以观察远端错误码。
	write := system.Ask(n.refs[leader], &clusterstore.RaftControlRequest{Group: client.control.group, Node: leader, Operation: clusterstore.RaftControlExecute, Timeout: 80 * time.Millisecond, Command: clusterstore.Command{Operation: clusterstore.Put, Key: "timed"}}, 2*time.Second)
	read := system.Ask(n.refs[leader], &clusterstore.RaftControlRequest{Group: client.control.group, Node: leader, Operation: clusterstore.RaftControlGet, Timeout: 80 * time.Millisecond, Key: "base"}, 2*time.Second)
	pending := system.Ask(n.refs[leader], &clusterstore.RaftControlRequest{Group: client.control.group, Node: leader, Operation: clusterstore.RaftControlExecute, Timeout: time.Minute, Command: clusterstore.Command{Operation: clusterstore.Put, Key: "pending"}}, 2*time.Second)
	result, err := write.Result()
	require.NoError(t, err)
	response := result.(*clusterstore.RaftControlResponse)
	require.ErrorIs(t, response.Execution().Err, clusterstore.ErrRaftOutcomeUnknown)
	require.Greater(t, response.Index, base.Index)
	result, err = read.Result()
	require.NoError(t, err)
	require.ErrorIs(t, result.(*clusterstore.RaftControlResponse).Record().Err, clusterstore.ErrRaftReadTimeout)
	n.systems[leader].Kill(n.refs[leader], false, "remote pending control stop")
	result, err = pending.Result()
	require.NoError(t, err)
	require.ErrorIs(t, result.(*clusterstore.RaftControlResponse).Execution().Err, clusterstore.ErrRaftOutcomeUnknown)
	n.partition()
}
