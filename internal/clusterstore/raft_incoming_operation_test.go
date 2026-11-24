package clusterstore

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func newIncomingDriver(t *testing.T) (*RaftActor, *operationTestContext, *storageSyncGate) {
	t.Helper()
	return newIncomingConfigurationDriver(t, []uint64{1, 2, 3}, nil)
}

func newIncomingConfigurationDriver(t *testing.T, voters, learners []uint64) (*RaftActor, *operationTestContext, *storageSyncGate) {
	t.Helper()
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "incoming.wal"), RaftConfig{GroupID: "proposal", NodeID: 1, Voters: voters, Learners: learners})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	campaignStorageNode(t, node)
	ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 2048)}, notifications: make(chan vivid.Message, 2048)}, sender: &proposalRouteRef{id: 2}, self: &proposalRouteRef{id: 1}}
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	transfer, err := NewRaftSnapshotTransfer(node, budget)
	require.NoError(t, err)
	driver := &RaftActor{opts: RaftActorOptions{Config: storage.config, MaxPendingExecutions: 1024, MaxPendingReads: 1024, MaxPendingBytes: 16 << 20, ElectionMin: time.Second, ElectionMax: 2 * time.Second, Routes: map[uint64]vivid.ActorRef{2: ctx.sender, 3: &proposalRouteRef{id: 3}}}, node: node, storage: storage, store: &Store{}, lifetime: &raftActorLifetime{}, transfer: transfer, pending: make(map[uint64]*raftWrite), readPending: make(map[uint64]*raftWrite)}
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
	return driver, ctx, gate
}

func incomingWire(t *testing.T, driver *RaftActor, kind RaftMessageType) *RaftWire {
	t.Helper()
	message := RaftMessage{Cluster: driver.node.cluster, Type: kind, From: 2, To: 1, Term: 4, Index: 1, LogTerm: 1}
	if kind == RaftAppendRequest {
		data, err := EncodeCommand(Command{Operation: Put, Key: "pending", Value: []byte("one")})
		require.NoError(t, err)
		message.Request, message.Commit = 9, 2
		message.Entries = []RaftEntry{{Index: 2, Term: 4, Data: data}}
	}
	data, err := EncodeRaftPacket(message)
	require.NoError(t, err)
	return &RaftWire{Data: data}
}

func TestRaftIncomingOperation_ReadsAndReplyAfterSync(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftAppendRequest} {
		driver, ctx, gate := newIncomingDriver(t)
		ctx.message = incomingWire(t, driver, kind)
		driver.OnReceive(ctx)
		waitStorageSave(t, gate.entered)
		require.NotNil(t, driver.operations.active.incoming)
		require.Empty(t, ctx.system.box.replies, "真实 Sync 阻塞期间不得发送协议应答")
		ctx.message = RaftRuntimeLocalGet{Key: "pending"}
		driver.OnReceive(ctx)
		record := operationReply(t, ctx).(RaftRuntimeRecord)
		require.NoError(t, record.Err)
		require.False(t, record.Exists)
		require.EqualValues(t, 1, record.Index)
		ctx.message = RaftRuntimeStatusRequest{}
		driver.OnReceive(ctx)
		status := operationReply(t, ctx).(RaftRuntimeStatus)
		require.True(t, status.Busy)
		require.Equal(t, RaftFollower, status.Role)
		require.EqualValues(t, 1, status.Term)
		require.EqualValues(t, 1, status.Commit)
		close(gate.resume)
		receiveOperation(t, driver, ctx)
		wire := operationReply(t, ctx).(*RaftWire)
		response, err := DecodeRaftPacket(wire.Data)
		require.NoError(t, err)
		require.False(t, response.Reject)
		require.EqualValues(t, 4, response.Term)
		require.EqualValues(t, 1, gate.count.Load())
		if kind == RaftAppendRequest {
			require.EqualValues(t, 2, driver.applied)
			value, exists := driver.store.Get("pending")
			require.True(t, exists)
			require.Equal(t, []byte("one"), value.Value)
		} else {
			require.EqualValues(t, 2, driver.node.hard.Vote)
		}
	}
}

func TestRaftIncomingOperation_ObserveAtCapacity(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftAppendRequest} {
		driver, ctx, gate := newIncomingDriver(t)
		ctx.message = incomingWire(t, driver, kind)
		driver.OnReceive(ctx)
		waitStorageSave(t, gate.entered)
		for range maxRaftOperations - 1 {
			ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "queued"}}
			driver.OnReceive(ctx)
		}
		packet := RaftMessage{Cluster: driver.node.cluster, Type: RaftVoteRequest, From: 3, To: 1, Term: 8, Index: 1, LogTerm: 1}
		data, err := EncodeRaftPacket(packet)
		require.NoError(t, err)
		ctx.message = &RaftWire{Data: data}
		ctx.sender = &proposalRouteRef{id: 9}
		driver.OnReceive(ctx)
		require.EqualValues(t, 4, driver.node.termHint, "伪造发送方不提高任期提示")
		ctx.sender = driver.opts.Routes[3]
		driver.OnReceive(ctx)
		require.EqualValues(t, 8, driver.node.termHint)
		require.Equal(t, maxRaftOperations-1, driver.operations.count)
		require.Empty(t, ctx.system.box.replies)
		close(gate.resume)
		receiveOperation(t, driver, ctx)
		for range maxRaftOperations - 1 {
			rejected := operationReply(t, ctx).(RaftRuntimeExecution)
			require.ErrorIs(t, rejected.Err, ErrRaftNotLeader)
		}
		require.Nil(t, driver.operations.active)
		require.Empty(t, ctx.system.box.replies, "旧授票或复制确认不能在完成后发出")
		require.EqualValues(t, 4, driver.node.hard.Term)
		if kind == RaftAppendRequest {
			require.EqualValues(t, 2, driver.applied, "已有 Leader 提交的日志不因后来任期提示而撤销")
		}
		ctx.message = &RaftWire{Data: data}
		driver.OnReceive(ctx)
		receiveOperation(t, driver, ctx)
		response, err := DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
		require.NoError(t, err)
		require.EqualValues(t, 8, response.Term)
	}
}

func TestRaftIncomingOperation_FailureAndInvalidSender(t *testing.T) {
	for _, mode := range []string{"error", "panic", "goexit"} {
		t.Run(mode, func(t *testing.T) {
			driver, ctx, gate := newIncomingDriver(t)
			storage := driver.storage
			wire := incomingWire(t, driver, RaftVoteRequest)
			ctx.sender = &proposalRouteRef{id: 9}
			ctx.message = wire
			driver.OnReceive(ctx)
			require.Nil(t, driver.operations.active)
			require.Nil(t, driver.node.pending)
			require.Equal(t, RaftLeader, driver.node.role)
			require.Empty(t, ctx.system.box.replies)
			ctx.sender = driver.opts.Routes[2]
			if mode == "error" {
				storage.journal.file = &failingJournalFile{journalFile: gate.journalFile, syncErr: io.ErrUnexpectedEOF}
			} else {
				storage.journal.file = interruptedSaveFile{journalFile: gate.journalFile, mode: mode}
			}
			driver.OnReceive(ctx)
			receiveOperation(t, driver, ctx)
			require.Error(t, driver.operations.status.Err)
			require.Nil(t, driver.node)
			require.Nil(t, storage.pending)
			require.Empty(t, ctx.system.box.replies, "失败或异常退出不得授票")
			recovered, err := OpenRaftStorage(storage.path, storage.config)
			require.NoError(t, err)
			defer recovered.Close()
		})
	}
}

func TestRaftIncomingOperation_RejectedPreparationEndsOldWaits(t *testing.T) {
	driver, ctx, _ := newIncomingDriver(t)
	driver.executionTerm = driver.node.hard.Term
	driver.executions = map[uint64]raftExecutionWait{2: {sender: ctx.sender, term: driver.executionTerm, deadline: time.Now().Add(time.Minute)}}
	// 有效协议不能覆盖已提交日志；准备失败也已观察新任期，须结束旧 Leader 的业务等待。
	packet := RaftMessage{Cluster: driver.node.cluster, Type: RaftAppendRequest, From: 2, To: 1, Term: 4, Request: 9,
		Entries: []RaftEntry{{Index: 1, Term: 4, Data: []byte("conflict")}}}
	data, err := EncodeRaftPacket(packet)
	require.NoError(t, err)
	ctx.message = &RaftWire{Data: data}
	driver.OnReceive(ctx)
	require.Nil(t, driver.operations.active)
	require.Nil(t, driver.node.pending)
	require.Equal(t, RaftFollower, driver.node.role)
	require.EqualValues(t, 1, driver.node.hard.Term)
	require.EqualValues(t, 4, driver.node.termHint)
	result := operationReply(t, ctx).(RaftRuntimeExecution)
	require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
	require.ErrorIs(t, result.Err, ErrRaftNotLeader)
	require.Empty(t, driver.executions)
	require.Empty(t, ctx.system.box.replies, "准备被拒绝时不发送复制确认")
}
