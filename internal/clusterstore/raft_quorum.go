package clusterstore

import "slices"

type raftVoteResult uint8

const (
	raftVotePending raftVoteResult = iota
	raftVoteWon
	raftVoteLost
)

// raftQuorum 分别核对当前与退出中的投票集合，Learner 不属于任一投票集合。
// outgoing 为空时为普通配置；联合配置不能将两组人数合并后计算多数派。
// 列表须已规范化且只读；该判据不负责激活配置或授予跨配置通信资格。
type raftQuorum struct {
	incoming []uint64
	outgoing []uint64
}

// newRaftJointQuorum 只构造已通过前置校验的联合判据，不改变当前节点或日志。
func newRaftJointQuorum(current RaftConfig, change raftConfigurationChange) (raftQuorum, error) {
	if err := change.check(current); err != nil {
		return raftQuorum{}, err
	}
	current, err := normalizeRaftConfig(current)
	if err != nil {
		return raftQuorum{}, err
	}
	return raftQuorum{incoming: slices.Clone(change.Voters), outgoing: current.Voters}, nil
}

// quorum 当前只接入固定配置，联合配置的持久化及应用边界尚未开放。
func (n *RaftNode) quorum() raftQuorum {
	return raftQuorum{incoming: n.config.Voters}
}

func (q raftQuorum) voter(id uint64) bool {
	_, incoming := slices.BinarySearch(q.incoming, id)
	_, outgoing := slices.BinarySearch(q.outgoing, id)
	return incoming || outgoing
}

// single 判断本节点能否独立构成每组多数派，不能只检查新配置是否只有一个成员。
func (q raftQuorum) single(id uint64) bool {
	return len(q.incoming) == 1 && q.incoming[0] == id && (len(q.outgoing) == 0 || len(q.outgoing) == 1 && q.outgoing[0] == id)
}

// result 只统计各组中的唯一编号；缺少的票仍待定，false 表示明确拒绝。
// 联合配置两组均获胜才获胜，任一组已不可能过半就失败。
func (q raftQuorum) result(votes map[uint64]bool) raftVoteResult {
	incoming := raftMajorityResult(q.incoming, votes)
	if len(q.outgoing) == 0 {
		return incoming
	}
	outgoing := raftMajorityResult(q.outgoing, votes)
	if incoming == raftVoteLost || outgoing == raftVoteLost {
		return raftVoteLost
	}
	if incoming == raftVoteWon && outgoing == raftVoteWon {
		return raftVoteWon
	}
	return raftVotePending
}

func raftMajorityResult(voters []uint64, votes map[uint64]bool) raftVoteResult {
	if len(voters) == 0 {
		return raftVoteLost // 零值判据不能授权竞选或读取。
	}
	needed, granted, rejected := len(voters)/2+1, 0, 0
	for _, id := range voters {
		vote, exists := votes[id]
		if !exists {
			continue
		}
		if vote {
			granted++
			if granted >= needed {
				return raftVoteWon
			}
		} else {
			rejected++
			if rejected > len(voters)-needed {
				return raftVoteLost
			}
		}
	}
	return raftVotePending
}

// matched 返回每组多数派均已持久化的最大位置；缺失进度按 0 处理。
// 仅计算匹配下界，调用方仍须检查当前任期、提交不回退及持久化发布边界。
func (q raftQuorum) matched(self, last uint64, peers map[uint64]*raftPeer) uint64 {
	index := raftMajorityMatch(q.incoming, self, last, peers)
	if len(q.outgoing) != 0 {
		index = min(index, raftMajorityMatch(q.outgoing, self, last, peers))
	}
	return index
}

func raftMajorityMatch(voters []uint64, self, last uint64, peers map[uint64]*raftPeer) uint64 {
	if len(voters) == 0 || len(voters) > maxRaftMembers {
		return 0
	}
	var positions [maxRaftMembers]uint64
	for i, id := range voters {
		if id == self {
			positions[i] = last
		} else if peer := peers[id]; peer != nil {
			positions[i] = peer.match
		}
	}
	matches := positions[:len(voters)]
	slices.Sort(matches)
	return matches[(len(matches)-1)/2]
}
