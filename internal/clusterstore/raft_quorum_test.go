package clusterstore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRaftQuorum_JointMajorities(t *testing.T) {
	q := raftQuorum{incoming: []uint64{3, 4, 5}, outgoing: []uint64{1, 2, 3}}
	for _, tc := range []struct {
		name  string
		votes map[uint64]bool
		want  raftVoteResult
	}{
		{"none", nil, raftVotePending},
		{"old only", map[uint64]bool{1: true, 2: true}, raftVotePending},
		{"new only", map[uint64]bool{4: true, 5: true}, raftVotePending},
		{"union majority", map[uint64]bool{1: true, 4: true, 5: true}, raftVotePending},
		{"both with overlap", map[uint64]bool{1: true, 3: true, 4: true}, raftVoteWon},
		{"both without overlap", map[uint64]bool{1: true, 2: true, 4: true, 5: true}, raftVoteWon},
		{"old loses", map[uint64]bool{1: false, 2: false, 4: true, 5: true}, raftVoteLost},
		{"new loses", map[uint64]bool{1: true, 2: true, 4: false, 5: false}, raftVoteLost},
		{"reject but possible", map[uint64]bool{3: false}, raftVotePending},
		{"foreign grants", map[uint64]bool{1: true, 3: true, 99: true, 100: true}, raftVotePending},
		{"foreign rejects", map[uint64]bool{1: true, 3: true, 4: true, 99: false}, raftVoteWon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, q.result(tc.votes))
		})
	}
	require.True(t, q.voter(1), "退出中的成员仍属于联合投票集合")
	require.True(t, q.voter(5))
	require.False(t, q.voter(6))
	require.False(t, q.single(3))
	for _, q := range []raftQuorum{
		{}, {incoming: []uint64{1}}, {incoming: []uint64{1}, outgoing: []uint64{1}},
		{incoming: []uint64{1}, outgoing: []uint64{1, 2, 3}},
		{incoming: []uint64{1}, outgoing: []uint64{2}},
	} {
		want := len(q.incoming) == 1 && (len(q.outgoing) == 0 || slices.Equal(q.incoming, q.outgoing))
		require.Equal(t, want, q.single(1))
		require.False(t, q.single(2))
	}
	require.Equal(t, raftVoteLost, (raftQuorum{}).result(map[uint64]bool{1: true}))
	require.Zero(t, (raftQuorum{}).matched(1, 100, nil))
	require.Equal(t, raftVoteLost, (raftQuorum{incoming: []uint64{1, 2}}).result(map[uint64]bool{1: false}), "偶数集合的半数拒绝已阻止严格多数派")
}

func TestRaftQuorum_JointFromChange(t *testing.T) {
	current := RaftConfig{GroupID: "joint", NodeID: 1, Version: 7, Voters: []uint64{3, 2, 1}, Learners: []uint64{4, 5}}
	data, err := encodeRaftConfigurationChange(current, []uint64{3, 4, 5}, []uint64{1, 2, 6})
	require.NoError(t, err)
	change, err := decodeRaftConfigurationChange(data)
	require.NoError(t, err)
	q, err := newRaftJointQuorum(current, change)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3}, q.outgoing)
	require.Equal(t, []uint64{3, 4, 5}, q.incoming)
	require.True(t, q.voter(1), "降级节点在退出集合中仍有投票权")
	require.True(t, q.voter(4), "新集合中的晋升资格仍须由外部接纳协议核对")
	require.False(t, q.voter(6), "两组之外的 Learner 不参与多数派")
	current.Voters[0], current.Learners[0] = 99, 99
	change.Voters[0], change.Learners[0] = 88, 88
	require.Equal(t, []uint64{1, 2, 3}, q.outgoing)
	require.Equal(t, []uint64{3, 4, 5}, q.incoming)
	change, err = decodeRaftConfigurationChange(data)
	require.NoError(t, err)
	current = RaftConfig{GroupID: "joint", NodeID: 1, Version: 7, Voters: []uint64{1, 2, 3}, Learners: []uint64{4, 5}}
	current.Version++
	invalid, err := newRaftJointQuorum(current, change)
	require.ErrorIs(t, err, ErrRaftConfigurationConflict)
	require.Equal(t, raftVoteLost, invalid.result(map[uint64]bool{1: true, 2: true, 3: true}))
	// 每个配置分别受成员上限约束，联合并集允许达到两倍上限。
	current.Version, current.Voters, current.Learners = 1, nil, nil
	var target []uint64
	for i := range maxRaftMembers {
		current.Voters = append(current.Voters, uint64(i+1))
		target = append(target, uint64(maxRaftMembers+i+1))
	}
	data, err = encodeRaftConfigurationChange(current, target, nil)
	require.NoError(t, err)
	change, err = decodeRaftConfigurationChange(data)
	require.NoError(t, err)
	q, err = newRaftJointQuorum(current, change)
	require.NoError(t, err)
	votes, peers := make(map[uint64]bool), make(map[uint64]*raftPeer)
	for i := range maxRaftMembers * 2 {
		id := uint64(i + 1)
		votes[id], peers[id] = true, &raftPeer{match: ^uint64(0)}
	}
	require.Equal(t, raftVoteWon, q.result(votes))
	require.Equal(t, ^uint64(0), q.matched(1, ^uint64(0), peers))
}

func TestRaftQuorum_MatchRequiresBoth(t *testing.T) {
	q := raftQuorum{incoming: []uint64{3, 4, 5}, outgoing: []uint64{1, 2, 3}}
	peers := map[uint64]*raftPeer{2: {match: 8}, 3: {match: 3}, 4: {match: 9}, 5: {match: 4}, 6: {match: 999}}
	require.EqualValues(t, 4, q.matched(1, 10, peers), "旧多数派位置 8、新多数派位置 4，必须取较小者")
	require.EqualValues(t, 3, q.matched(99, 999, peers), "不属于任何投票集合的自身进度不能凑票")
	delete(peers, 4)
	require.EqualValues(t, 3, q.matched(1, 10, peers))
	peers[5] = nil
	require.Zero(t, q.matched(1, 10, peers), "缺失和 nil 进度均按尚未复制处理")
	require.EqualValues(t, 7, (raftQuorum{incoming: []uint64{1, 2}}).matched(1, 9, map[uint64]*raftPeer{2: {match: 7}}))
}

// quorumVoteOracle 使用总赞成、缺失数量核对判据，不依赖生产实现的提前结束分支。
func quorumVoteOracle(voters []uint64, votes map[uint64]bool) raftVoteResult {
	if len(voters) == 0 {
		return raftVoteLost
	}
	granted, missing := 0, 0
	for _, id := range voters {
		vote, exists := votes[id]
		if !exists {
			missing++
		} else if vote {
			granted++
		}
	}
	if granted > len(voters)/2 {
		return raftVoteWon
	}
	if granted+missing <= len(voters)/2 {
		return raftVoteLost
	}
	return raftVotePending
}

func TestRaftQuorum_ExhaustiveVotesAndIntersection(t *testing.T) {
	// 穷举五节点范围的所有非空新旧集合与每个成员的赞成、拒绝、未响应。
	for oldMask := 1; oldMask < 32; oldMask++ {
		for newMask := 1; newMask < 32; newMask++ {
			var q raftQuorum
			for i := range 5 {
				if oldMask&(1<<i) != 0 {
					q.outgoing = append(q.outgoing, uint64(i+1))
				}
				if newMask&(1<<i) != 0 {
					q.incoming = append(q.incoming, uint64(i+1))
				}
			}
			for state := range 243 {
				votes := map[uint64]bool{99: true, 100: false}
				value := state
				for i := range 5 {
					if digit := value % 3; digit != 0 {
						votes[uint64(i+1)] = digit == 2
					}
					value /= 3
				}
				old, next := quorumVoteOracle(q.outgoing, votes), quorumVoteOracle(q.incoming, votes)
				want := raftVotePending
				if old == raftVoteLost || next == raftVoteLost {
					want = raftVoteLost
				} else if old == raftVoteWon && next == raftVoteWon {
					want = raftVoteWon
				}
				if got := q.result(votes); got != want {
					t.Fatalf("old=%b new=%b votes=%v: got=%v want=%v", oldMask, newMask, votes, got, want)
				}
			}
			var winners []int
			for mask := range 32 {
				votes := make(map[uint64]bool)
				for i := range 5 {
					if mask&(1<<i) != 0 {
						votes[uint64(i+1)] = true
					}
				}
				if q.result(votes) == raftVoteWon {
					for _, other := range winners {
						require.NotZero(t, mask&other&oldMask, "任意联合多数派在旧组中相交")
						require.NotZero(t, mask&other&newMask, "任意联合多数派在新组中相交")
					}
					winners = append(winners, mask)
				}
			}
		}
	}
}

func TestRaftQuorum_RandomMatchBounds(t *testing.T) {
	random := rand.New(rand.NewPCG(71, 93))
	for round := range 5000 {
		var q raftQuorum
		peers := make(map[uint64]*raftPeer)
		for i := range 12 {
			id := uint64(i + 1)
			if random.IntN(2) == 0 {
				q.incoming = append(q.incoming, id)
			}
			if random.IntN(2) == 0 {
				q.outgoing = append(q.outgoing, id)
			}
			if random.IntN(3) != 0 {
				peers[id] = &raftPeer{match: random.Uint64() % 16}
			}
		}
		if len(q.incoming) == 0 || len(q.outgoing) == 0 {
			continue
		}
		self, last := random.Uint64()%14+1, random.Uint64()%16
		got := q.matched(self, last, peers)
		// 用逐位置数已复制成员的方式寻找可同时取得两组多数派的最大下界。
		var want uint64
		for index := uint64(1); index <= 16; index++ {
			votes := make(map[uint64]bool)
			for id := uint64(1); id <= 14; id++ {
				match := uint64(0)
				if id == self {
					match = last
				} else if peer := peers[id]; peer != nil {
					match = peer.match
				}
				votes[id] = match >= index
			}
			if quorumVoteOracle(q.incoming, votes) == raftVoteWon && quorumVoteOracle(q.outgoing, votes) == raftVoteWon {
				want = index
			}
		}
		require.Equal(t, want, got, "round=%d", round)
	}
}

func TestRaftQuorum_RuntimeIgnoresUnrelatedVotes(t *testing.T) {
	network := newRaftConfigurationNetwork(t, []uint64{1, 2, 3, 4, 5}, []uint64{6, 7})
	leader := network.nodes[1]
	_, err := leader.Campaign()
	require.NoError(t, err)
	leader.votes[6], leader.votes[7], leader.votes[99] = true, true, true
	require.False(t, leader.electionVote(RaftMessage{From: 2}), "多数派不能依赖 map 总长度")
	require.True(t, leader.electionVote(RaftMessage{From: 3}))
	network = newRaftNetwork(t, 5)
	network.campaign(t, 1)
	network.drain(t)
	leader = network.nodes[1]
	_, err = leader.beginRead()
	require.NoError(t, err)
	leader.read.acknowledged[99], leader.read.acknowledged[100] = true, true
	response := RaftMessage{Type: RaftReadResponse, From: 2, Term: leader.hard.Term, Request: leader.read.request, Index: leader.read.index}
	leader.readResponse(response)
	require.False(t, leader.read.ready)
	response.From = 3
	leader.readResponse(response)
	require.True(t, leader.read.ready)
	// 缺少复制进度不 panic，也不能将未复制的票计入提交。
	index, _, err := leader.Propose([]byte("pending"))
	require.NoError(t, err)
	leader.peers[2], leader.peers[3] = nil, nil
	commit, err := leader.commitIndex()
	require.NoError(t, err)
	require.Less(t, commit, index)
}

func BenchmarkRaftQuorum(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		for _, joint := range []bool{false, true} {
			b.Run(fmt.Sprintf("members-%d/joint-%t", count, joint), func(b *testing.B) {
				var q raftQuorum
				votes := make(map[uint64]bool)
				peers := make(map[uint64]*raftPeer)
				for i := range count {
					id := uint64(i + 1)
					q.incoming = append(q.incoming, id)
					votes[id], peers[id] = true, &raftPeer{match: 9}
					if joint {
						old := id + uint64(count)
						q.outgoing = append(q.outgoing, old)
						votes[old], peers[old] = true, &raftPeer{match: 8}
					}
				}
				want := uint64(9)
				if joint {
					want = 8
				}
				b.ReportAllocs()
				for b.Loop() {
					if q.result(votes) != raftVoteWon || q.matched(1, 10, peers) != want {
						b.Fatal("多数派判据不符合预期")
					}
				}
			})
		}
	}
}
