package clusterstore

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func prepareTestElection(t *testing.T, node *RaftNode, campaign bool) *raftElection {
	t.Helper()
	if campaign {
		election, err := node.prepareCampaign()
		require.NoError(t, err)
		return election
	}
	election, err := node.prepareElection(termResponse(node, RaftVoteResponse, node.hard.Term))
	require.NoError(t, err)
	return election
}

func TestRaftElection_PublishAfterSync(t *testing.T) {
	for _, voters := range [][]uint64{{1}, {1, 2, 3}} {
		for _, campaign := range []bool{true, false} {
			if !campaign && len(voters) == 1 {
				continue
			}
			t.Run(fmt.Sprint(len(voters), "/", campaign), func(t *testing.T) {
				node, storage, path := newProposalNode(t, voters)
				node.follow(0)
				if !campaign {
					_, err := node.Campaign()
					require.NoError(t, err)
				}
				before := node.hard
				gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
				storage.journal.file = gate
				election := prepareTestElection(t, node, campaign)
				done := make(chan struct{})
				t.Cleanup(func() {
					select {
					case <-gate.resume:
					default:
						close(gate.resume)
					}
					waitStorageSave(t, done)
				})
				go func() { defer close(done); election.persist() }()
				waitStorageSave(t, gate.entered)
				status, err := node.Status()
				require.NoError(t, err)
				require.NotEqual(t, RaftLeader, status.Role)
				require.Equal(t, before.Term, status.Term)
				require.EqualValues(t, 1, status.LastIndex)
				require.EqualValues(t, 1, status.Commit)
				_, err = node.advanceElection(election)
				require.ErrorIs(t, err, ErrRaftStorageBusy)
				_, err = node.Campaign()
				require.ErrorIs(t, err, ErrRaftStorageBusy)
				if len(voters) > 1 {
					_, err = node.Step(termResponse(node, RaftVoteResponse, election.hard.Term))
					require.ErrorIs(t, err, ErrRaftStorageBusy)
				}
				close(gate.resume)
				waitStorageSave(t, done)
				require.Equal(t, before, node.hard, "后台完成不能提前发布任期或日志")
				out, err := node.advanceElection(election)
				require.NoError(t, err)
				require.EqualValues(t, 1, gate.count.Load())
				if campaign && len(voters) > 1 {
					require.Equal(t, RaftCandidate, node.role)
					require.Len(t, out, 2)
					for _, m := range out {
						require.Equal(t, RaftVoteRequest, m.Type)
						require.Equal(t, before.Term+1, m.Term)
						require.EqualValues(t, 1, m.Index)
						require.EqualValues(t, 1, m.LogTerm)
					}
				} else {
					require.Equal(t, RaftLeader, node.role)
					entry, err := storage.Entry(2)
					require.NoError(t, err)
					require.Empty(t, entry.Data)
					require.Equal(t, node.hard.Term, entry.Term)
					if len(voters) == 1 {
						require.Empty(t, out)
						require.EqualValues(t, 2, node.hard.Commit)
					} else {
						require.Len(t, out, 2)
						require.EqualValues(t, 1, node.hard.Commit, "空操作本地落盘仍须等待复制多数派")
					}
				}
				require.Nil(t, election.storage)
				_, err = node.advanceElection(election)
				require.ErrorIs(t, err, ErrInvalidRaftUpdate)
				require.NoError(t, storage.Close())
				recovered, err := OpenRaftStorage(path, storage.config)
				require.NoError(t, err)
				defer recovered.Close()
				require.Equal(t, node.hard, recovered.state.hard)
				restarted, err := NewRaftNode(recovered)
				require.NoError(t, err)
				require.Equal(t, RaftFollower, restarted.role)
			})
		}
	}
}

func TestRaftElection_RevokedAndOldCompletion(t *testing.T) {
	for _, campaign := range []bool{true, false} {
		for _, higher := range []bool{true, false} {
			t.Run(fmt.Sprint(campaign, "/", higher), func(t *testing.T) {
				node, _, _ := newProposalNode(t, []uint64{1, 2, 3})
				node.follow(0)
				if !campaign {
					_, err := node.Campaign()
					require.NoError(t, err)
				}
				election := prepareTestElection(t, node, campaign)
				m := termResponse(node, RaftVoteResponse, election.hard.Term+1)
				if !higher {
					m.Type, m.Term, m.Request = RaftAppendRequest, election.hard.Term, 1
				}
				require.True(t, node.observePersistence(m))
				require.True(t, election.revoked)
				require.NoError(t, election.persist())
				out, err := node.advanceElection(election)
				require.NoError(t, err)
				require.Empty(t, out)
				require.Equal(t, RaftFollower, node.role)
				require.Empty(t, node.votes)
				require.Empty(t, node.peers)
				// 最高提示与下一轮自投票一起保存，不在准备阶段同步刷盘。
				next, err := node.prepareCampaign()
				require.NoError(t, err)
				require.Equal(t, max(m.Term, node.hard.Term)+1, next.hard.Term)
				_, err = node.advanceElection(election)
				require.ErrorIs(t, err, ErrInvalidRaftUpdate)
				require.Same(t, &next.raftPersistence, node.pending)
				require.NoError(t, next.persist())
				out, err = node.advanceElection(next)
				require.NoError(t, err)
				require.Len(t, out, 2)
			})
		}
	}
}

func TestRaftElection_OnlyCurrentMajority(t *testing.T) {
	node, _, _ := newProposalNode(t, []uint64{1, 2, 3, 4, 5})
	node.follow(0)
	_, err := node.Campaign()
	require.NoError(t, err)
	m := termResponse(node, RaftVoteResponse, node.hard.Term)
	for _, invalid := range []RaftMessage{
		{Cluster: node.cluster, Type: RaftVoteResponse, From: 9, To: 1, Term: m.Term},
		termResponse(node, RaftVoteResponse, m.Term-1),
		termResponse(node, RaftVoteResponse, m.Term+1),
	} {
		election, err := node.prepareElection(invalid)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Nil(t, election)
	}
	m.Reject = true
	election, err := node.prepareElection(m)
	require.NoError(t, err)
	require.Nil(t, election)
	m.Reject = false
	for range 2 {
		election, err = node.prepareElection(m)
		require.NoError(t, err)
		require.Nil(t, election, "重复选票不构成多数派")
	}
	m.From = 3
	election, err = node.prepareElection(m)
	require.NoError(t, err)
	require.NotNil(t, election)
	_, err = node.prepareElection(m)
	require.ErrorIs(t, err, ErrRaftStorageBusy)
	require.NoError(t, election.persist())
	out, err := node.advanceElection(election)
	require.NoError(t, err)
	require.Len(t, out, 4)
}

func TestRaftElection_PersistenceFailure(t *testing.T) {
	for _, campaign := range []bool{true, false} {
		for _, capacity := range []bool{false, true} {
			node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
			node.follow(0)
			if !campaign {
				_, err := node.Campaign()
				require.NoError(t, err)
			}
			before := node.hard
			election := prepareTestElection(t, node, campaign)
			if capacity {
				storage.journal.offset = maxJournalBytes
			} else {
				storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
			}
			require.Error(t, election.persist())
			out, err := node.advanceElection(election)
			require.Error(t, err)
			require.Empty(t, out)
			require.Equal(t, before, node.hard)
			require.NotEqual(t, RaftLeader, node.role)
			require.Nil(t, node.pending)
		}
	}
}

func TestRaftElection_SingleVoterAtomicRecovery(t *testing.T) {
	config := RaftConfig{GroupID: "election-tail", NodeID: 1, Voters: []uint64{1}}
	directory := t.TempDir()
	path := filepath.Join(directory, "source.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	start := storage.journal.offset
	election, err := node.prepareCampaign()
	require.NoError(t, err)
	require.NoError(t, election.persist())
	require.Zero(t, node.hard.Term, "模拟尚未接纳完成就关闭，恢复应以 WAL 为准")
	require.NoError(t, storage.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	for end := start; end <= int64(len(data)); end++ {
		partial := filepath.Join(directory, fmt.Sprint(end)+".wal")
		require.NoError(t, os.WriteFile(partial, data[:end], 0600))
		recovered, err := OpenRaftStorage(partial, config)
		require.NoError(t, err)
		hard, err := recovered.State()
		require.NoError(t, err)
		last, err := recovered.LastIndex()
		require.NoError(t, err)
		if end == int64(len(data)) {
			require.Equal(t, RaftHardState{Term: 1, Vote: 1, Commit: 1}, hard)
			require.EqualValues(t, 1, last)
		} else {
			require.Equal(t, RaftHardState{}, hard, "截断批次不能仅恢复自投票或空操作提交")
			require.Zero(t, last)
		}
		require.NoError(t, recovered.Close())
	}
}

func TestRaftElection_ExhaustedHint(t *testing.T) {
	node, storage, _ := newProposalNode(t, []uint64{1, 2, 3})
	node.follow(0)
	node.termHint = ^uint64(0)
	before := storage.journal.Sequence()
	election, err := node.prepareCampaign()
	require.ErrorIs(t, err, ErrRaftExhausted)
	require.Nil(t, election)
	require.Nil(t, node.pending)
	require.Equal(t, before, storage.journal.Sequence())
}
