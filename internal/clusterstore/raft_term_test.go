package clusterstore

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func termResponse(node *RaftNode, kind RaftMessageType, term uint64) RaftMessage {
	m := RaftMessage{Cluster: node.cluster, Type: kind, From: 2, To: 1, Term: term}
	if kind != RaftVoteResponse {
		m.Request = 9
	}
	if kind == RaftReadResponse {
		m.Index = 1
	}
	return m
}

func TestRaftTermResponse_PublishAfterSync(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftVoteResponse, RaftAppendResponse, RaftReadResponse} {
		for _, role := range []RaftRole{RaftLeader, RaftCandidate} {
			node, storage, path := newProposalNode(t, []uint64{1, 2, 3})
			node.role = role
			node.votes = map[uint64]bool{1: true}
			gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
			storage.journal.file = gate
			persistence, err := node.prepareTermResponse(termResponse(node, kind, 4))
			require.NoError(t, err)
			require.Equal(t, RaftFollower, node.role)
			require.Empty(t, node.votes, "更高任期的授票响应不能用于选举自己")
			require.Empty(t, node.peers)
			done := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-gate.resume:
				default:
					close(gate.resume)
				}
				waitStorageSave(t, done)
			})
			go func() { defer close(done); persistence.persist() }()
			waitStorageSave(t, gate.entered)
			status, err := node.Status()
			require.NoError(t, err)
			require.EqualValues(t, 1, status.Term)
			require.EqualValues(t, 1, status.Commit)
			require.ErrorIs(t, node.advancePersistence(persistence), ErrRaftStorageBusy)
			_, err = node.Campaign()
			require.ErrorIs(t, err, ErrRaftStorageBusy)
			_, err = node.Step(termResponse(node, kind, 5))
			require.ErrorIs(t, err, ErrRaftStorageBusy)
			close(gate.resume)
			waitStorageSave(t, done)
			require.EqualValues(t, 1, node.hard.Term, "后台 I/O 结束不代表已经发布")
			require.NoError(t, node.advancePersistence(persistence))
			require.Equal(t, RaftHardState{Term: 4, Commit: 1}, node.hard)
			require.EqualValues(t, 1, gate.count.Load())
			require.Nil(t, persistence.storage)
			require.Nil(t, persistence.metrics)
			require.ErrorIs(t, node.advancePersistence(persistence), ErrInvalidRaftUpdate)
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, storage.config)
			require.NoError(t, err)
			require.Equal(t, node.hard, recovered.state.hard)
			require.NoError(t, recovered.Close())
		}
	}
}

func TestRaftTermResponse_ObservedTermAndInvalidInput(t *testing.T) {
	node, _, _ := newProposalNode(t, []uint64{1, 2, 3})
	message := termResponse(node, RaftVoteResponse, 4)
	for _, mutate := range []func(*RaftMessage){
		func(m *RaftMessage) { m.Term = 1 },
		func(m *RaftMessage) { m.Cluster[0] ^= 1 },
		func(m *RaftMessage) { m.To = 3 },
		func(m *RaftMessage) { m.From = 9 },
		func(m *RaftMessage) { m.Request = 1 },
		func(m *RaftMessage) { m.Type = RaftVoteRequest },
		func(m *RaftMessage) { m.Type, m.Request, m.Index, m.Match = RaftSnapshotResponse, 1, 1, 1 },
	} {
		invalid := message
		mutate(&invalid)
		persistence, err := node.prepareTermResponse(invalid)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Nil(t, persistence)
		require.Nil(t, node.pending)
		require.Equal(t, RaftLeader, node.role)
	}
	persistence, err := node.prepareTermResponse(message)
	require.NoError(t, err)
	_, err = node.prepareTermResponse(message)
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	require.True(t, node.observePersistence(termResponse(node, RaftReadResponse, 8)))
	require.False(t, node.observePersistence(termResponse(node, RaftReadResponse, 7)))
	require.NoError(t, persistence.persist())
	require.NoError(t, node.advancePersistence(persistence))
	require.EqualValues(t, 4, node.hard.Term)
	// 响应正文已经过期，仍须先保存此前观察到的最高任期，不能重新接纳旧确认。
	next, err := node.prepareTermResponse(termResponse(node, RaftAppendResponse, 2))
	require.NoError(t, err)
	require.ErrorIs(t, node.advancePersistence(persistence), ErrInvalidRaftUpdate)
	require.Same(t, next, node.pending)
	require.NoError(t, next.persist())
	require.NoError(t, node.advancePersistence(next))
	require.Equal(t, RaftHardState{Term: 8, Commit: 1}, node.hard)
	require.Equal(t, RaftFollower, node.role)
	require.Empty(t, node.peers)
}

func TestRaftTermResponse_PersistenceFailure(t *testing.T) {
	for _, capacity := range []bool{false, true} {
		node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
		persistence, err := node.prepareTermResponse(termResponse(node, RaftVoteResponse, 4))
		require.NoError(t, err)
		if capacity {
			storage.journal.offset = maxJournalBytes
		} else {
			storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
		}
		require.Error(t, persistence.persist())
		require.Error(t, node.advancePersistence(persistence))
		require.EqualValues(t, 1, node.hard.Term)
		require.EqualValues(t, 4, node.termHint)
		require.Equal(t, RaftFollower, node.role, "保存失败不能恢复旧 Leader 权限")
		require.Nil(t, node.pending)
		if capacity {
			require.Nil(t, node.failed)
		} else {
			require.Error(t, node.failed)
		}
	}
}
