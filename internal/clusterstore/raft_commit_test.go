package clusterstore

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func commitAcknowledgment(node *RaftNode) RaftMessage {
	peer := node.peers[2]
	return RaftMessage{Cluster: node.cluster, Type: RaftAppendResponse, From: 2, To: node.config.NodeID,
		Term: node.hard.Term, Request: peer.request, Index: peer.previous, Match: peer.sent}
}

func TestRaftCommit_PublishAfterSyncAndHigherTerm(t *testing.T) {
	for _, higher := range []bool{false, true} {
		node, storage, path := newProposalNode(t, []uint64{1, 2, 3})
		index, _, err := node.Propose([]byte("majority"))
		require.NoError(t, err)
		gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
		storage.journal.file = gate
		commit, out, err := node.prepareCommit(commitAcknowledgment(node))
		require.NoError(t, err)
		require.Empty(t, out)
		require.NotNil(t, commit)
		done := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-gate.resume:
			default:
				close(gate.resume)
			}
			waitStorageSave(t, done)
		})
		go func() { defer close(done); commit.persist() }()
		waitStorageSave(t, gate.entered)
		status, err := node.Status()
		require.NoError(t, err)
		require.EqualValues(t, 1, status.Commit)
		require.Equal(t, index, status.LastIndex, "已追加日志可见不等于已经提交")
		entries, err := node.Committed(1)
		require.NoError(t, err)
		require.Empty(t, entries)
		_, err = node.advanceCommitSave(commit)
		require.ErrorIs(t, err, ErrRaftStorageBusy)
		_, err = node.Heartbeat()
		require.ErrorIs(t, err, ErrRaftStorageBusy)
		if higher {
			require.True(t, node.observePersistence(RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 3, To: 1, Term: 8, Index: index, LogTerm: 1}))
			require.Equal(t, RaftFollower, node.role)
		}
		close(gate.resume)
		waitStorageSave(t, done)
		require.EqualValues(t, 1, node.hard.Commit)
		out, err = node.advanceCommitSave(commit)
		require.NoError(t, err)
		require.Equal(t, index, node.hard.Commit, "已接纳的多数派确认不会因后来任期提示而撤销")
		if higher {
			require.Empty(t, out, "旧 Leader 不再发送提交通知")
		} else {
			require.Len(t, out, 2)
		}
		require.Nil(t, commit.storage)
		require.Nil(t, commit.metrics)
		entries, err = node.Committed(1)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, []byte("majority"), entries[0].Data)
		_, err = node.advanceCommitSave(commit)
		require.ErrorIs(t, err, ErrInvalidRaftUpdate)
		require.NoError(t, storage.Close())
		recovered, err := OpenRaftStorage(path, storage.config)
		require.NoError(t, err)
		require.Equal(t, node.hard, recovered.state.hard)
		require.NoError(t, recovered.Close())
	}
}

func TestRaftCommit_OnlyMatchingBatch(t *testing.T) {
	node, _, _ := newProposalNode(t, []uint64{1, 2, 3})
	_, _, err := node.Propose([]byte("pending"))
	require.NoError(t, err)
	message := commitAcknowledgment(node)
	for _, mutate := range []func(*RaftMessage){
		func(m *RaftMessage) { m.Request++ },
		func(m *RaftMessage) { m.Index++ },
		func(m *RaftMessage) { m.Match++ },
		func(m *RaftMessage) { m.Term++ },
		func(m *RaftMessage) { m.Cluster[0] ^= 1 },
	} {
		invalid := message
		mutate(&invalid)
		commit, out, _ := node.prepareCommit(invalid)
		require.Nil(t, commit)
		require.Empty(t, out)
		require.Nil(t, node.pending)
		require.EqualValues(t, 1, node.hard.Commit)
	}
	commit, _, err := node.prepareCommit(message)
	require.NoError(t, err)
	require.NotNil(t, commit)
	require.NoError(t, commit.persist())
	_, err = node.advanceCommitSave(commit)
	require.NoError(t, err)
	commit, out, err := node.prepareCommit(message)
	require.NoError(t, err)
	require.Nil(t, commit, "旧批次确认不能重复准备提交或确认后续批次")
	require.Empty(t, out)
}

func TestRaftCommit_PersistenceFailure(t *testing.T) {
	for _, capacity := range []bool{false, true} {
		node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
		_, _, err := node.Propose([]byte("pending"))
		require.NoError(t, err)
		commit, _, err := node.prepareCommit(commitAcknowledgment(node))
		require.NoError(t, err)
		if capacity {
			storage.journal.offset = maxJournalBytes
		} else {
			storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
		}
		require.Error(t, commit.persist())
		out, err := node.advanceCommitSave(commit)
		require.Error(t, err)
		require.Empty(t, out)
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
