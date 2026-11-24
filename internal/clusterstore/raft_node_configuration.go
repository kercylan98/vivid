package clusterstore

import (
	"errors"
	"slices"
)

var ErrRaftLearnerNotReady = errors.New("raft learner has not confirmed the current log tail")

func (s *RaftStorage) configurationProgress() *raftConfigurationProgress {
	return s.state.configuration
}

// configurationQuorum 在联合记录持久化后使用双多数派，完成记录提交后才回到稳定配置。
// 不以准备中的状态授予投票权，也不根据 Gossip 成员推导配置。
func configurationQuorum(initial RaftConfig, progress *raftConfigurationProgress) raftQuorum {
	if progress == nil {
		return raftQuorum{incoming: initial.Voters}
	}
	if progress.jointIndex != 0 {
		return raftQuorum{incoming: progress.pending.Voters, outgoing: progress.stable.Voters}
	}
	return raftQuorum{incoming: progress.stable.Voters}
}

// configurationMember 查询已发布配置中的通信成员，不能用它代替投票多数派判据。
func configurationMember(initial RaftConfig, progress *raftConfigurationProgress, id uint64) bool {
	if progress == nil {
		return initial.member(id)
	}
	if progress.stable.member(id) {
		return true
	}
	if progress.jointIndex != 0 {
		if _, found := slices.BinarySearch(progress.pending.Voters, id); found {
			return true
		}
		_, found := slices.BinarySearch(progress.pending.Learners, id)
		return found
	}
	return false
}

// supportsConfiguration 保留初始通信身份边界，只允许已登记成员之间的角色变更与移除。
// 新成员接入、跨启动配置的通信及公共驱动应用另行接通。
func (n *RaftNode) supportsConfiguration(voters, learners []uint64) bool {
	for _, members := range [][]uint64{voters, learners} {
		for _, id := range members {
			if !n.config.member(id) {
				return false
			}
		}
	}
	return true
}

func (n *RaftNode) member(id uint64) bool {
	_, found := slices.BinarySearch(n.members, id)
	return found
}

func (n *RaftNode) configurationVersion() uint64 {
	if n.configuration != nil {
		return n.configuration.stable.Version
	}
	return n.config.Version
}

// refreshConfiguration 与硬状态在持久化发布后交接；固定配置和普通追加不重建成员列表。
// 旧读确认和竞选不得跨配置复用，保留成员的复制进度则不因角色变化丢失。
func (n *RaftNode) refreshConfiguration() error {
	progress := n.storage.configurationProgress()
	if progress == n.configuration {
		return nil
	}
	if progress != nil && (!n.supportsConfiguration(progress.stable.Voters, progress.stable.Learners) || progress.jointIndex != 0 && !n.supportsConfiguration(progress.pending.Voters, progress.pending.Learners)) {
		return n.fail(ErrRaftConfigurationUnsupported)
	}
	n.configuration = progress
	if progress == nil {
		n.members = raftMembers(n.config)
	} else {
		n.members = raftMembers(progress.stable)
		if progress.jointIndex != 0 {
			n.members = slices.Concat(n.members, progress.pending.Voters, progress.pending.Learners)
			slices.Sort(n.members)
			n.members = slices.Compact(n.members)
		}
	}
	n.read = nil
	if n.role == RaftCandidate || !n.quorum().voter(n.config.NodeID) {
		n.follow(0)
	}
	if n.role == RaftLeader {
		last, err := n.storage.LastIndex()
		if err != nil {
			return n.fail(err)
		}
		for id := range n.peers {
			if !n.member(id) {
				delete(n.peers, id)
			}
		}
		for _, id := range n.members {
			if id != n.config.NodeID && n.peers[id] == nil {
				next := last
				if next != ^uint64(0) {
					next++
				}
				n.peers[id] = &raftPeer{next: next}
			}
		}
	}
	return nil
}

// proposeConfiguration 仅供共识核心推进已登记成员的变更，不是公共集群配置入口。
func (n *RaftNode) proposeConfiguration(voters, learners []uint64) (uint64, []RaftMessage, error) {
	if err := n.writable(); err != nil {
		return 0, nil, err
	}
	if n.role != RaftLeader {
		return 0, nil, ErrRaftNotLeader
	}
	current := n.config
	if n.configuration != nil {
		if n.configuration.jointIndex != 0 {
			return 0, nil, ErrRaftConfigurationInProgress
		}
		current = n.configuration.stable
	}
	data, err := encodeRaftConfigurationChange(current, voters, learners)
	if err != nil {
		return 0, nil, err
	}
	if !n.supportsConfiguration(voters, learners) {
		return 0, nil, ErrRaftConfigurationUnsupported
	}
	if err := n.checkLearnerPromotion(current, voters); err != nil {
		return 0, nil, err
	}
	return n.appendConfiguration(RaftEntryConfiguration, data)
}

// checkLearnerPromotion 只约束新晋升成员，不阻止移除或降级已有投票成员。
// Match 来自本任 Leader 的完整持久化确认；发出日志、块确认和业务应用位置均不能替代它。
func (n *RaftNode) checkLearnerPromotion(current RaftConfig, voters []uint64) error {
	var last uint64
	for _, id := range voters {
		if current.voter(id) {
			continue
		}
		if _, learner := slices.BinarySearch(current.Learners, id); !learner {
			return ErrRaftLearnerNotReady
		}
		if last == 0 {
			var err error
			last, err = n.storage.LastIndex()
			if err != nil {
				return n.fail(err)
			}
		}
		peer := n.peers[id]
		if peer == nil || peer.snapshot || peer.match < last {
			return ErrRaftLearnerNotReady
		}
	}
	return nil
}

func (n *RaftNode) completeConfiguration() (uint64, []RaftMessage, error) {
	if err := n.writable(); err != nil {
		return 0, nil, err
	}
	if n.role != RaftLeader {
		return 0, nil, ErrRaftNotLeader
	}
	progress := n.configuration
	if progress == nil || progress.jointIndex == 0 || progress.jointIndex > n.hard.Commit || progress.finalIndex != 0 {
		return 0, nil, ErrRaftConfigurationInProgress
	}
	return n.appendConfiguration(RaftEntryConfigurationFinal, progress.pending.encode())
}

func (n *RaftNode) appendConfiguration(kind RaftEntryType, data []byte) (uint64, []RaftMessage, error) {
	last, err := n.storage.LastIndex()
	if err != nil {
		return 0, nil, n.fail(err)
	}
	if last == ^uint64(0) {
		return 0, nil, ErrRaftExhausted
	}
	index := last + 1
	// 联合记录自身必须由新旧两组确认，不能使用旧单投票成员的原子提交快捷路径。
	if err := n.save(n.hard, []RaftEntry{{Index: index, Term: n.hard.Term, Type: kind, Data: data}}); err != nil {
		return 0, nil, err
	}
	if err := n.advanceCommit(); err != nil {
		return index, nil, err
	}
	if n.role != RaftLeader {
		return index, nil, nil
	}
	out, err := n.broadcast()
	return index, out, err
}

// fixedRaftMessage 保留公共 Actor 驱动的阶段边界，不因核心支持配置日志而暗中开放变更。
func (n *RaftNode) fixedRaftMessage(m RaftMessage) bool {
	if (m.Type == RaftAppendRequest || m.Type == RaftVoteRequest || m.Type == RaftSnapshotRequest) && !n.config.voter(m.From) {
		return false
	}
	if m.Type == RaftVoteRequest && !n.config.voter(n.config.NodeID) {
		return false
	}
	for _, entry := range m.Entries {
		if entry.Type != RaftEntryNormal {
			return false
		}
	}
	return m.Snapshot == nil || !isRaftConfigurationSnapshot(m.Snapshot.Data)
}

func (n *RaftNode) fixedSnapshotPacket(p SnapshotPacket) bool {
	if !n.config.voter(p.ID.From) {
		return false
	}
	return p.Type != SnapshotChunk || p.Offset != 0 || !isRaftConfigurationSnapshot(p.Data)
}
