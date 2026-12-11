package clusterstore

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRaftTermOperation_ReadsAndSupersededResponse(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftVoteResponse, RaftAppendResponse, RaftReadResponse} {
		driver, ctx, gate := newIncomingDriver(t)
		data, err := EncodeRaftPacket(termResponse(driver.node, kind, 4))
		require.NoError(t, err)
		ctx.message = &RaftWire{Data: data}
		driver.OnReceive(ctx)
		waitStorageSave(t, gate.entered)
		require.NotNil(t, driver.operations.active.term)
		require.Equal(t, RaftFollower, driver.node.role)
		require.Empty(t, ctx.system.box.replies)
		ctx.message = RaftRuntimeLocalGet{Key: "pending"}
		driver.OnReceive(ctx)
		record := operationReply(t, ctx).(RaftRuntimeRecord)
		require.NoError(t, record.Err)
		require.EqualValues(t, 1, record.Index)
		ctx.message = RaftRuntimeStatusRequest{}
		driver.OnReceive(ctx)
		status := operationReply(t, ctx).(RaftRuntimeStatus)
		require.True(t, status.Busy)
		require.EqualValues(t, 1, status.Term)
		// 在新任期发布前观察到更高响应，不能让本次完成恢复旧角色。
		higher := termResponse(driver.node, RaftVoteResponse, 8)
		higher.From = 3
		data, err = EncodeRaftPacket(higher)
		require.NoError(t, err)
		ctx.sender = driver.opts.Routes[3]
		ctx.message = &RaftWire{Data: data}
		driver.OnReceive(ctx)
		require.EqualValues(t, 8, driver.node.termHint)
		close(gate.resume)
		receiveOperation(t, driver, ctx)
		require.EqualValues(t, 4, driver.node.hard.Term)
		receiveOperation(t, driver, ctx)
		require.EqualValues(t, 8, driver.node.hard.Term)
		require.Zero(t, driver.node.hard.Vote)
		require.Equal(t, RaftFollower, driver.node.role)
		require.Empty(t, ctx.system.box.replies, "响应只能更新任期，不产生应答、选举或复制确认")
	}
}

func TestRaftTermOperation_CapacityAndOldWaits(t *testing.T) {
	driver, ctx, gate := newIncomingDriver(t)
	driver.executionTerm = driver.node.hard.Term
	driver.executions = map[uint64]raftExecutionWait{2: {sender: ctx.sender, term: 1, deadline: time.Now().Add(time.Minute)}}
	driver.reads = []raftReadWait{{sender: ctx.sender, key: "pending", term: 1, deadline: time.Now().Add(time.Minute)}}
	data, err := EncodeRaftPacket(termResponse(driver.node, RaftAppendResponse, 4))
	require.NoError(t, err)
	ctx.message = &RaftWire{Data: data}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	for range maxRaftOperations - 1 {
		ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "queued"}}
		driver.OnReceive(ctx)
	}
	higher := termResponse(driver.node, RaftVoteResponse, 8)
	higher.From = 3
	data, err = EncodeRaftPacket(higher)
	require.NoError(t, err)
	ctx.message = &RaftWire{Data: data}
	ctx.sender = &proposalRouteRef{id: 9}
	driver.OnReceive(ctx)
	require.EqualValues(t, 4, driver.node.termHint)
	ctx.sender = driver.opts.Routes[3]
	driver.OnReceive(ctx)
	require.EqualValues(t, 8, driver.node.termHint)
	require.Equal(t, maxRaftOperations-1, driver.operations.count)
	close(gate.resume)
	receiveOperation(t, driver, ctx)
	ended := operationReply(t, ctx).(RaftRuntimeExecution)
	require.ErrorIs(t, ended.Err, ErrRaftOutcomeUnknown)
	read := operationReply(t, ctx).(RaftRuntimeRecord)
	require.ErrorIs(t, read.Err, ErrRaftNotLeader)
	for range maxRaftOperations - 1 {
		ended := operationReply(t, ctx).(RaftRuntimeExecution)
		require.ErrorIs(t, ended.Err, ErrRaftNotLeader)
	}
	require.Nil(t, driver.operations.active)
	require.Empty(t, ctx.system.box.replies)
	require.EqualValues(t, 4, driver.node.hard.Term)
	require.EqualValues(t, 8, driver.node.termHint, "被容量拒绝的正文不能丢失最高任期提示")
}

func TestRaftTermOperation_FailureAndInterruptedPersistence(t *testing.T) {
	for _, mode := range []string{"error", "panic", "goexit"} {
		driver, ctx, gate := newIncomingDriver(t)
		storage := driver.storage
		if mode == "error" {
			storage.journal.file = &failingJournalFile{journalFile: gate.journalFile, syncErr: io.ErrUnexpectedEOF}
		} else {
			storage.journal.file = interruptedSaveFile{journalFile: gate.journalFile, mode: mode}
		}
		data, err := EncodeRaftPacket(termResponse(driver.node, RaftVoteResponse, 4))
		require.NoError(t, err)
		ctx.message = &RaftWire{Data: data}
		driver.OnReceive(ctx)
		receiveOperation(t, driver, ctx)
		require.Error(t, driver.operations.status.Err)
		require.Nil(t, driver.node)
		require.Nil(t, storage.pending)
		require.Empty(t, ctx.system.box.replies)
		recovered, err := OpenRaftStorage(storage.path, storage.config)
		require.NoError(t, err)
		require.NoError(t, recovered.Close())
	}
}
