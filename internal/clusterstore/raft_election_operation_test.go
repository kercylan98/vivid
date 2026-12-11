package clusterstore

import (
	"io"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

type electionTestScheduler struct {
	vivid.Scheduler
	count int
}

func (s *electionTestScheduler) Once(vivid.ActorRef, time.Duration, vivid.Message, ...vivid.ScheduleOption) (vivid.ScheduledTask, error) {
	s.count++
	return nil, nil
}

func newElectionDriver(t *testing.T, campaign bool) (*RaftActor, *operationTestContext, *storageSyncGate) {
	t.Helper()
	driver, ctx, gate := newIncomingDriver(t)
	driver.node.follow(0)
	driver.opts.HeartbeatInterval = time.Millisecond
	ctx.scheduler = new(electionTestScheduler)
	if campaign {
		ctx.message = raftActorTick{lifetime: driver.lifetime}
	} else {
		// 测试准备阶段不经过阻塞门；门只覆盖当选空操作。
		driver.storage.journal.file = gate.journalFile
		_, err := driver.node.Campaign()
		require.NoError(t, err)
		driver.storage.journal.file = gate
		data, err := EncodeRaftPacket(termResponse(driver.node, RaftVoteResponse, driver.node.hard.Term))
		require.NoError(t, err)
		ctx.message = &RaftWire{Data: data}
	}
	driver.operations.status = driver.runtimeStatus()
	return driver, ctx, gate
}

func TestRaftElectionOperation_DiagnosticsAndCompletion(t *testing.T) {
	for _, campaign := range []bool{true, false} {
		driver, ctx, gate := newElectionDriver(t, campaign)
		before := driver.node.hard
		driver.OnReceive(ctx)
		waitStorageSave(t, gate.entered)
		require.NotNil(t, driver.operations.active.election)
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
		require.Equal(t, before.Term, status.Term)
		require.NotEqual(t, RaftLeader, status.Role)
		close(gate.resume)
		receiveOperation(t, driver, ctx)
		require.Nil(t, driver.operations.active)
		kind := RaftAppendRequest
		if campaign {
			kind = RaftVoteRequest
			require.Equal(t, RaftCandidate, driver.node.role)
			require.Equal(t, 1, ctx.scheduler.(*electionTestScheduler).count)
		} else {
			require.Equal(t, RaftLeader, driver.node.role)
		}
		for range 2 {
			wire := operationReply(t, ctx).(*RaftWire)
			m, err := DecodeRaftPacket(wire.Data)
			require.NoError(t, err)
			require.Equal(t, kind, m.Type)
		}
		require.EqualValues(t, 1, gate.count.Load())
	}
}

func TestRaftElectionOperation_RevokedAtCapacity(t *testing.T) {
	for _, campaign := range []bool{true, false} {
		for _, higher := range []bool{true, false} {
			driver, ctx, gate := newElectionDriver(t, campaign)
			driver.OnReceive(ctx)
			waitStorageSave(t, gate.entered)
			for range maxRaftOperations - 1 {
				ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "queued"}}
				driver.OnReceive(ctx)
			}
			term := driver.operations.active.election.hard.Term
			m := termResponse(driver.node, RaftVoteResponse, term+2)
			if !higher {
				m.Type, m.Term, m.Request = RaftAppendRequest, term, 1
			}
			data, err := EncodeRaftPacket(m)
			require.NoError(t, err)
			ctx.message = &RaftWire{Data: data}
			ctx.sender = &proposalRouteRef{id: 9}
			driver.OnReceive(ctx)
			require.False(t, driver.operations.active.election.revoked)
			ctx.sender = driver.opts.Routes[2]
			driver.OnReceive(ctx)
			require.True(t, driver.operations.active.election.revoked)
			require.Equal(t, maxRaftOperations-1, driver.operations.count)
			close(gate.resume)
			receiveOperation(t, driver, ctx)
			for range maxRaftOperations - 1 {
				result := operationReply(t, ctx).(RaftRuntimeExecution)
				require.ErrorIs(t, result.Err, ErrRaftNotLeader)
			}
			require.Empty(t, ctx.system.box.replies, "队列丢弃的有效任期或 Leader 消息仍须撤销竞选")
			require.Nil(t, driver.operations.active)
			require.Equal(t, RaftFollower, driver.node.role)
			require.Equal(t, term, driver.node.hard.Term)
		}
	}
}

func TestRaftElectionOperation_FailureAndInterruptedPersistence(t *testing.T) {
	for _, campaign := range []bool{true, false} {
		for _, mode := range []string{"error", "capacity", "panic", "goexit"} {
			driver, ctx, gate := newElectionDriver(t, campaign)
			storage := driver.storage
			switch mode {
			case "error":
				storage.journal.file = &failingJournalFile{journalFile: gate.journalFile, syncErr: io.ErrUnexpectedEOF}
			case "capacity":
				storage.journal.offset = maxJournalBytes
			default:
				storage.journal.file = interruptedSaveFile{journalFile: gate.journalFile, mode: mode}
			}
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
}
