package clusterstore

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

func newProposalNode(t *testing.T, voters []uint64) (*RaftNode, *RaftStorage, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proposal.wal")
	storage, err := CreateRaftStorage(path, RaftConfig{GroupID: "proposal", NodeID: 1, Voters: voters})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	campaignStorageNode(t, node)
	return node, storage, path
}

func TestRaftProposal_StableStateAndHigherTerm(t *testing.T) {
	node, storage, path := newProposalNode(t, []uint64{1, 2, 3})
	gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
	storage.journal.file = gate
	proposal, err := node.prepareProposal([]byte("old-leader"))
	require.NoError(t, err)
	sequence := node.sequence
	done := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
		waitStorageSave(t, done)
	})
	go func() { defer close(done); proposal.persist() }()
	waitStorageSave(t, gate.entered)
	status, err := node.Status()
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Commit)
	require.EqualValues(t, 1, status.LastIndex)
	entries, err := node.Committed(0)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	_, err = node.Heartbeat()
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	_, err = node.Campaign()
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	_, _, err = node.Propose([]byte("second"))
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	_, err = node.beginRead()
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	require.ErrorIs(t, node.Compact(nil), ErrRaftStorageBusy)
	_, err = node.SendSnapshot(2)
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	transfer, err := NewRaftSnapshotTransfer(node, budget)
	require.NoError(t, err)
	defer transfer.Close()
	_, err = transfer.Send(2, time.Now())
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	frame, snapshotOut, err := transfer.Step(SnapshotPacket{Type: SnapshotChunk, ID: SnapshotTransferID{
		Cluster: node.cluster, Session: [16]byte{1}, From: 2, To: 1, Term: 5, Request: 1, Index: 3, LogTerm: 3, Size: 1,
	}, Data: []byte{1}}, time.Now())
	require.ErrorIs(t, err, ErrRaftStorageBusy, "快照分块不能绕过提案持久化顺序")
	require.Nil(t, frame)
	require.Empty(t, snapshotOut)
	require.Nil(t, node.failed)
	message := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 2, To: 1, Term: 5, Index: 1, LogTerm: 1}
	_, err = node.Step(message)
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	for _, mutate := range []func(*RaftMessage){
		func(m *RaftMessage) { m.Cluster[0] ^= 1 },
		func(m *RaftMessage) { m.From = 9 },
		func(m *RaftMessage) { m.To = 3 },
		func(m *RaftMessage) { m.LogTerm = m.Term + 1 },
		func(m *RaftMessage) { m.Type = 255 },
	} {
		invalid := message
		mutate(&invalid)
		require.False(t, node.observePersistence(invalid))
		require.Equal(t, RaftLeader, node.role)
		require.Zero(t, node.termHint)
	}
	require.True(t, node.observePersistence(message))
	require.Equal(t, RaftFollower, node.role)
	require.Zero(t, node.leader)
	require.EqualValues(t, 1, node.hard.Term, "观察更高任期不等于已刷盘，也不能提前授票")
	require.EqualValues(t, 5, node.termHint)
	message.Term = 3
	require.False(t, node.observePersistence(message), "低于最高已观察任期的乱序消息不能覆盖角色线索")
	require.EqualValues(t, 5, node.termHint, "乱序消息不能降低已观察任期")
	_, _, err = node.advanceProposal(proposal)
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	close(gate.resume)
	waitStorageSave(t, done)
	index, out, err := node.advanceProposal(proposal)
	require.ErrorIs(t, err, ErrRaftNotLeader)
	require.EqualValues(t, 2, index)
	require.Empty(t, out, "旧任期提案保存成功也不能重新广播或复活旧角色")
	require.Equal(t, sequence, node.sequence)
	require.EqualValues(t, 1, node.hard.Commit)
	require.EqualValues(t, 1, gate.count.Load())
	// 下一条协议处理先固定最高已观察任期，不能向乱序候选者授予更低任期的票。
	out, err = node.Step(message)
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.True(t, out[0].Reject)
	require.EqualValues(t, 5, out[0].Term)
	require.EqualValues(t, 2, gate.count.Load())
	require.Equal(t, RaftHardState{Term: 5, Commit: 1}, node.hard)
	_, _, err = node.advanceProposal(proposal)
	require.ErrorIs(t, err, ErrInvalidRaftUpdate)
	require.NoError(t, storage.Close())
	recovered, err := OpenRaftStorage(path, storage.config)
	require.NoError(t, err)
	defer recovered.Close()
	require.Equal(t, RaftHardState{Term: 5, Commit: 1}, recovered.state.hard)
	require.EqualValues(t, 2, recovered.state.lastIndex())
}

func TestRaftProposal_CompletionAndMetrics(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, voters := range [][]uint64{{1}, {1, 2, 3}} {
			node, storage, _ := newProposalNode(t, voters)
			collector := metrics.NewDefaultMetrics()
			if enabled {
				node.storage = newRaftStorageMetrics(storage, collector)
			}
			proposal, err := node.prepareProposal([]byte("one"))
			require.NoError(t, err)
			require.NoError(t, proposal.persist())
			index, out, err := node.advanceProposal(proposal)
			require.NoError(t, err)
			require.Nil(t, proposal.storage)
			require.Nil(t, proposal.metrics)
			require.EqualValues(t, 2, index)
			if len(voters) == 1 {
				require.Empty(t, out)
				require.EqualValues(t, 2, node.hard.Commit)
			} else {
				require.Len(t, out, 2)
				require.EqualValues(t, 1, node.hard.Commit)
				require.NoError(t, acknowledgeStorageProposal(node))
				require.EqualValues(t, 2, node.hard.Commit)
			}
			next, err := node.prepareProposal([]byte("two"))
			require.NoError(t, err)
			_, _, err = node.advanceProposal(proposal)
			require.ErrorIs(t, err, ErrInvalidRaftUpdate)
			require.Same(t, &next.raftPersistence, node.pending)
			require.NoError(t, next.persist())
			_, _, err = node.advanceProposal(next)
			require.NoError(t, err)
			if enabled {
				snapshot := collector.Snapshot()
				require.Zero(t, snapshot.GaugeOrZero(metrics.CoordinationStorageInProgressGauge))
				histogram, exists := snapshot.Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
				require.True(t, exists)
				want := 2
				if len(voters) > 1 {
					want++ // 多数派提交仍为独立保存。
				}
				require.EqualValues(t, want, histogram.Count)
			}
		}
	}
}

func TestRaftProposal_SameTermLeaderCancels(t *testing.T) {
	node, _, _ := newProposalNode(t, []uint64{1, 2, 3})
	proposal, err := node.prepareProposal([]byte("stale"))
	require.NoError(t, err)
	require.True(t, node.observePersistence(RaftMessage{Cluster: node.cluster, Type: RaftReadRequest, From: 2, To: 1, Term: node.hard.Term, Request: 1, Index: 1}))
	require.Equal(t, RaftFollower, node.role)
	require.EqualValues(t, 2, node.leader)
	require.NoError(t, proposal.persist())
	index, out, err := node.advanceProposal(proposal)
	require.ErrorIs(t, err, ErrRaftNotLeader)
	require.EqualValues(t, 2, index)
	require.Empty(t, out)
	require.EqualValues(t, 1, node.hard.Commit)
	_, err = node.Heartbeat()
	require.ErrorIs(t, err, ErrRaftNotLeader)
}

func TestRaftProposal_ObservedTermSaveFailure(t *testing.T) {
	node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
	proposal, err := node.prepareProposal([]byte("stale"))
	require.NoError(t, err)
	message := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 2, To: 1, Term: 9, Index: 2, LogTerm: 1}
	require.True(t, node.observePersistence(message))
	require.NoError(t, proposal.persist())
	_, out, err := node.advanceProposal(proposal)
	require.ErrorIs(t, err, ErrRaftNotLeader)
	require.Empty(t, out)
	storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
	out, err = node.Step(message)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Empty(t, out, "更高任期持久化失败不能授票或发送其他确认")
	require.EqualValues(t, 1, node.hard.Term)
	require.Error(t, node.failed)
}

func TestRaftProposal_PersistenceFailure(t *testing.T) {
	for _, capacity := range []bool{false, true} {
		node, storage, _ := newProposalNode(t, []uint64{1})
		proposal, err := node.prepareProposal([]byte("failed"))
		require.NoError(t, err)
		if capacity {
			storage.journal.offset = maxJournalBytes
		} else {
			storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
		}
		require.Error(t, proposal.persist())
		index, out, err := node.advanceProposal(proposal)
		require.Error(t, err)
		require.Zero(t, index)
		require.Empty(t, out)
		require.Nil(t, node.pending)
		require.EqualValues(t, 1, node.hard.Commit)
		if capacity {
			require.ErrorIs(t, err, ErrJournalCapacity)
			require.Nil(t, node.failed)
		} else {
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Error(t, node.failed)
		}
	}
}
