package clusterstore

import (
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

type proposalRouteRef struct {
	vivid.ActorRef
	id uint64
}

func (r *proposalRouteRef) Equals(other vivid.ActorRef) bool {
	ref, ok := other.(*proposalRouteRef)
	return ok && r.id == ref.id
}

func TestRaftProposalOperation_LocalReadsDuringSync(t *testing.T) {
	driver, ctx, gate, _ := newOperationDriver(t)
	ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "pending", Value: []byte("one")}}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	require.NotNil(t, driver.operations.active.proposal)
	ctx.message = RaftRuntimeLocalGet{Key: "pending"}
	driver.OnReceive(ctx)
	local := operationReply(t, ctx).(RaftRuntimeRecord)
	require.NoError(t, local.Err)
	require.False(t, local.Exists, "未完成持久化的提案不能进入本地已应用查询")
	require.EqualValues(t, 1, local.Index)
	ctx.message = RaftRuntimeLocalLog{}
	driver.OnReceive(ctx)
	log := operationReply(t, ctx).(RaftRuntimeLog)
	require.NoError(t, log.Err)
	require.Len(t, log.Entries, 1, "诊断只返回此前已提交日志")
	require.Zero(t, driver.operations.count, "本地诊断不再排到提案刷盘之后")
	ctx.message = RaftRuntimeGet{Key: "pending"}
	driver.OnReceive(ctx)
	require.Equal(t, 1, driver.operations.count, "一致性读取仍须等待提案完成，不能从旧状态提前确认")
	require.Empty(t, ctx.system.box.replies)
	close(gate.resume)
	receiveOperation(t, driver, ctx)
	require.NoError(t, operationReply(t, ctx).(RaftRuntimeExecution).Err)
	receiveOperation(t, driver, ctx)
	consistent := operationReply(t, ctx).(RaftRuntimeRecord)
	require.NoError(t, consistent.Err)
	require.True(t, consistent.Exists)
	require.Equal(t, []byte("one"), consistent.Value)
}

func TestRaftProposalOperation_HigherTermAtCapacity(t *testing.T) {
	node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
	ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 2048)}, notifications: make(chan vivid.Message, 2048)}, sender: &proposalRouteRef{id: 9}, self: &proposalRouteRef{id: 1}}
	peer := &proposalRouteRef{id: 2}
	driver := &RaftActor{opts: RaftActorOptions{Config: storage.config, MaxPendingExecutions: 1024, MaxPendingReads: 1024, Routes: map[uint64]vivid.ActorRef{2: peer}}, node: node, storage: storage, store: &Store{}, lifetime: &raftActorLifetime{}}
	driver.apply(ctx)
	driver.operations = &raftActorOperations{status: driver.runtimeStatus(), group: node.cluster}
	gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
	storage.journal.file = gate
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
		ctx.message = new(vivid.OnKill)
		driver.OnReceive(ctx)
	})
	ctx.message = &RaftControlRequest{Group: node.cluster, Node: 1, Operation: RaftControlExecute, Command: Command{Operation: Put, Key: "stale"}}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	for range maxRaftOperations - 1 {
		ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "queued"}}
		driver.OnReceive(ctx)
	}
	require.Equal(t, maxRaftOperations-1, driver.operations.count)
	packet := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 2, To: 1, Term: 8, Index: 1, LogTerm: 1}
	data, err := EncodeRaftPacket(packet)
	require.NoError(t, err)
	ctx.message = &RaftWire{Data: data}
	ctx.sender = &proposalRouteRef{id: 7}
	driver.OnReceive(ctx)
	require.Equal(t, RaftLeader, node.role, "伪造发送方不能撤销当前角色")
	require.Zero(t, node.termHint)
	ctx.sender = peer
	driver.OnReceive(ctx)
	require.Equal(t, RaftFollower, node.role, "普通入口满额也不能继续使用已过期角色")
	require.EqualValues(t, 8, node.termHint)
	require.EqualValues(t, 1, node.hard.Term)
	require.Equal(t, maxRaftOperations-1, driver.operations.count)
	ctx.message = RaftRuntimeStatusRequest{}
	driver.OnReceive(ctx)
	status := operationReply(t, ctx).(RaftRuntimeStatus)
	require.Equal(t, RaftFollower, status.Role)
	require.EqualValues(t, 1, status.Term, "状态只报告已持久化任期")
	require.True(t, status.Busy)
	require.Empty(t, ctx.system.box.replies, "不得在新任期刷盘前授票")
	close(gate.resume)
	receiveOperation(t, driver, ctx)
	result := operationReply(t, ctx).(*RaftControlResponse)
	require.True(t, result.valid())
	require.ErrorIs(t, result.Err(), ErrRaftOutcomeUnknown)
	require.EqualValues(t, 2, result.Index)
	for range maxRaftOperations - 1 {
		rejected := operationReply(t, ctx).(RaftRuntimeExecution)
		require.ErrorIs(t, rejected.Err, ErrRaftNotLeader)
		require.Zero(t, rejected.Index)
	}
	require.Nil(t, driver.operations.active)
	require.Zero(t, driver.operations.bytes)
	require.Empty(t, ctx.system.box.replies, "旧提案不能广播复制消息")
	require.EqualValues(t, 1, node.hard.Commit)
	_, exists := driver.store.Get("stale")
	require.False(t, exists)
	// 队列满时已丢弃请求正文，后续协议处理仍须先保存最高任期提示。
	out, err := node.Step(RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 3, To: 1, Term: 7, Index: 1, LogTerm: 1})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.True(t, out[0].Reject)
	require.EqualValues(t, 8, out[0].Term)
	require.EqualValues(t, 2, gate.count.Load())
}
