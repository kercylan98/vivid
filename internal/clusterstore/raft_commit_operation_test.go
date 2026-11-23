package clusterstore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func prepareCommitDriver(t *testing.T) (*RaftActor, *operationTestContext, *storageSyncGate, uint64) {
	t.Helper()
	driver, ctx, gate := newIncomingDriver(t)
	driver.storage.journal.file = gate.journalFile
	data, err := EncodeCommand(Command{Operation: Put, Key: "committed", Value: []byte("one")})
	require.NoError(t, err)
	index, _, err := driver.node.Propose(data)
	require.NoError(t, err)
	driver.storage.journal.file = gate
	driver.executionTerm = driver.node.hard.Term
	driver.executions = map[uint64]raftExecutionWait{index: {sender: ctx.sender, term: driver.executionTerm, deadline: time.Now().Add(time.Minute)}}
	packet, err := EncodeRaftPacket(commitAcknowledgment(driver.node))
	require.NoError(t, err)
	ctx.message = &RaftWire{Data: packet}
	return driver, ctx, gate, index
}

func TestRaftCommitOperation_ReadsAndKnownResultAfterHigherTerm(t *testing.T) {
	for _, higher := range []bool{false, true} {
		driver, ctx, gate, index := prepareCommitDriver(t)
		driver.OnReceive(ctx)
		waitStorageSave(t, gate.entered)
		require.NotNil(t, driver.operations.active.commit)
		require.Empty(t, ctx.system.box.replies, "提交位置刷盘前不能发出成功结果或广播")
		ctx.message = RaftRuntimeLocalGet{Key: "committed"}
		driver.OnReceive(ctx)
		record := operationReply(t, ctx).(RaftRuntimeRecord)
		require.NoError(t, record.Err)
		require.False(t, record.Exists)
		require.EqualValues(t, 1, record.Index)
		ctx.message = RaftRuntimeStatusRequest{}
		driver.OnReceive(ctx)
		status := operationReply(t, ctx).(RaftRuntimeStatus)
		require.True(t, status.Busy)
		require.EqualValues(t, 1, status.Commit)
		if higher {
			for range maxRaftOperations - 1 {
				ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "queued"}}
				driver.OnReceive(ctx)
			}
			packet, err := EncodeRaftPacket(RaftMessage{Cluster: driver.node.cluster, Type: RaftVoteRequest, From: 3, To: 1, Term: 8, Index: index, LogTerm: 1})
			require.NoError(t, err)
			ctx.sender = driver.opts.Routes[3]
			ctx.message = &RaftWire{Data: packet}
			driver.OnReceive(ctx)
			require.Equal(t, RaftFollower, driver.node.role)
			require.EqualValues(t, 8, driver.node.termHint)
		}
		close(gate.resume)
		receiveOperation(t, driver, ctx)
		if !higher {
			for range 2 {
				wire := operationReply(t, ctx).(*RaftWire)
				packet, err := DecodeRaftPacket(wire.Data)
				require.NoError(t, err)
				require.Equal(t, index, packet.Commit)
			}
		}
		result := operationReply(t, ctx).(RaftRuntimeExecution)
		require.NoError(t, result.Err, "已取得多数派并刷盘应用的命令不应退化为结果未知")
		require.True(t, result.Result.Applied)
		require.Equal(t, index, result.Index)
		if higher {
			for range maxRaftOperations - 1 {
				rejected := operationReply(t, ctx).(RaftRuntimeExecution)
				require.ErrorIs(t, rejected.Err, ErrRaftNotLeader)
			}
		}
		require.Empty(t, ctx.system.box.replies)
		require.Equal(t, index, driver.applied)
		require.Empty(t, driver.executions)
		value, exists := driver.store.Get("committed")
		require.True(t, exists)
		require.Equal(t, []byte("one"), value.Value)
	}
}

func TestRaftCommitOperation_InterruptedPersistence(t *testing.T) {
	for _, mode := range []string{"panic", "goexit"} {
		driver, ctx, gate, _ := prepareCommitDriver(t)
		storage := driver.storage
		storage.journal.file = interruptedSaveFile{journalFile: gate.journalFile, mode: mode}
		driver.OnReceive(ctx)
		receiveOperation(t, driver, ctx)
		result := operationReply(t, ctx).(RaftRuntimeExecution)
		require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
		require.Error(t, driver.operations.status.Err)
		require.Nil(t, driver.node)
		require.Nil(t, storage.pending)
		require.Empty(t, ctx.system.box.replies)
		recovered, err := OpenRaftStorage(storage.path, storage.config)
		require.NoError(t, err)
		require.NoError(t, recovered.Close())
	}
}
