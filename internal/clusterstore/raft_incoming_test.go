package clusterstore

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRaftIncoming_PublishAndRecover(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftAppendRequest} {
		t.Run(map[RaftMessageType]string{RaftVoteRequest: "vote", RaftAppendRequest: "append"}[kind], func(t *testing.T) {
			node, storage, path := newProposalNode(t, []uint64{1, 2, 3})
			_, _, err := node.Propose([]byte("old-suffix"))
			require.NoError(t, err)
			message := RaftMessage{Cluster: node.cluster, Type: kind, From: 2, To: 1, Term: 4, Index: 2, LogTerm: 1}
			if kind == RaftAppendRequest {
				message.Index, message.Request, message.Commit = 1, 9, 2
				message.Entries = []RaftEntry{{Index: 2, Term: 4, Data: []byte("new")}}
			}
			gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
			storage.journal.file = gate
			incoming, err := node.prepareIncoming(message)
			require.NoError(t, err)
			if len(message.Entries) != 0 {
				message.Entries[0].Data[0] = 'x'
			}
			done := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-gate.resume:
				default:
					close(gate.resume)
				}
				waitStorageSave(t, done)
			})
			go func() { defer close(done); incoming.persist() }()
			waitStorageSave(t, gate.entered)
			status, err := node.Status()
			require.NoError(t, err)
			require.EqualValues(t, 1, status.Term)
			require.EqualValues(t, 1, status.Commit)
			require.Equal(t, RaftFollower, status.Role)
			old, err := storage.Entry(2)
			require.NoError(t, err)
			require.Equal(t, []byte("old-suffix"), old.Data)
			out, err := node.advanceIncoming(incoming)
			require.ErrorIs(t, err, ErrRaftStorageBusy)
			require.Empty(t, out, "刷盘结束前不得授票或确认复制")
			_, err = node.Step(message)
			require.ErrorIs(t, err, ErrRaftStorageBusy)
			close(gate.resume)
			waitStorageSave(t, done)
			require.EqualValues(t, 1, node.hard.Term, "I/O 完成仍须由邮箱发布状态")
			out, err = node.advanceIncoming(incoming)
			require.NoError(t, err)
			require.Len(t, out, 1)
			require.False(t, out[0].Reject)
			require.EqualValues(t, 4, out[0].Term)
			require.EqualValues(t, 1, gate.count.Load(), "任期与授票或日志变更共用一次刷盘")
			require.Nil(t, incoming.storage)
			require.Nil(t, incoming.metrics)
			if kind == RaftVoteRequest {
				require.Equal(t, RaftHardState{Term: 4, Vote: 2, Commit: 1}, node.hard)
			} else {
				require.EqualValues(t, 2, out[0].Match)
				require.Equal(t, RaftHardState{Term: 4, Commit: 2}, node.hard)
				entry, err := storage.Entry(2)
				require.NoError(t, err)
				require.Equal(t, []byte("new"), entry.Data)
			}
			_, err = node.advanceIncoming(incoming)
			require.ErrorIs(t, err, ErrInvalidRaftUpdate)
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, storage.config)
			require.NoError(t, err)
			defer recovered.Close()
			require.Equal(t, node.hard, recovered.state.hard)
		})
	}
}

func TestRaftIncoming_HigherTermSuppressesReply(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftAppendRequest} {
		node, _, _ := newProposalNode(t, []uint64{1, 2, 3})
		message := RaftMessage{Cluster: node.cluster, Type: kind, From: 2, To: 1, Term: 4, Index: 1, LogTerm: 1}
		if kind == RaftAppendRequest {
			message.Request = 9
		}
		incoming, err := node.prepareIncoming(message)
		require.NoError(t, err)
		require.False(t, node.observePersistence(RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 3, To: 1, Term: 3, Request: 8}), "低于在途任期的消息不能改变当前角色线索")
		require.True(t, node.observePersistence(RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 3, To: 1, Term: 8, Index: 1, LogTerm: 1}))
		require.False(t, node.observePersistence(RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 2, To: 1, Term: 4, Request: 9, Index: 1, LogTerm: 1}))
		require.Zero(t, node.leader, "低任期 Leader 线索不能覆盖已观察的更高任期")
		require.NoError(t, incoming.persist())
		out, err := node.advanceIncoming(incoming)
		require.NoError(t, err)
		require.Empty(t, out, "旧任期保存成功也不能再应答")
		require.EqualValues(t, 4, node.hard.Term)
		out, err = node.Step(RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 3, To: 1, Term: 7, Index: 1, LogTerm: 1})
		require.NoError(t, err)
		require.Len(t, out, 1)
		require.True(t, out[0].Reject)
		require.EqualValues(t, 8, out[0].Term)
		require.Zero(t, node.hard.Vote)
	}
}

func TestRaftIncoming_NoChangeAndVoteExclusion(t *testing.T) {
	node, _, _ := newProposalNode(t, []uint64{1, 2, 3})
	message := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 2, To: 1, Term: 4, Index: 1, LogTerm: 1}
	incoming, err := node.prepareIncoming(message)
	require.NoError(t, err)
	require.NoError(t, incoming.persist())
	_, err = node.advanceIncoming(incoming)
	require.NoError(t, err)
	for _, from := range []uint64{2, 3} {
		message.From = from
		next, err := node.prepareIncoming(message)
		require.NoError(t, err)
		require.Nil(t, next.write, "重复授票与同任期改投拒绝不增加 WAL 记录")
		_, err = node.advanceIncoming(next)
		require.ErrorIs(t, err, ErrRaftStorageBusy)
		_, err = node.advanceIncoming(incoming)
		require.ErrorIs(t, err, ErrInvalidRaftUpdate)
		require.Same(t, &next.raftPersistence, node.pending)
		require.NoError(t, next.persist())
		require.ErrorIs(t, next.persist(), ErrInvalidRaftUpdate)
		out, err := node.advanceIncoming(next)
		require.NoError(t, err)
		require.Len(t, out, 1)
		require.Equal(t, from != 2, out[0].Reject)
		require.EqualValues(t, 2, node.hard.Vote)
	}
}

func TestRaftIncoming_SaveFailure(t *testing.T) {
	for _, capacity := range []bool{false, true} {
		node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
		incoming, err := node.prepareIncoming(RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 2, To: 1, Term: 4, Index: 1, LogTerm: 1})
		require.NoError(t, err)
		if capacity {
			storage.journal.offset = maxJournalBytes
		} else {
			storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
		}
		require.Error(t, incoming.persist())
		out, err := node.advanceIncoming(incoming)
		require.Error(t, err)
		require.Empty(t, out)
		require.EqualValues(t, 1, node.hard.Term)
		require.Equal(t, RaftFollower, node.role)
		require.EqualValues(t, 4, node.termHint, "容量拒绝也不能恢复原任期权限")
		if capacity {
			require.ErrorIs(t, err, ErrJournalCapacity)
			require.Nil(t, node.failed)
		} else {
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Error(t, node.failed)
		}
	}
}
