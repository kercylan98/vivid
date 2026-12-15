package clusterstore

import (
	"errors"
	"slices"
)

var ErrRaftLearnerNotReady = errors.New("raft learner has not confirmed the current log tail")

func (s *RaftStorage) configurationProgress() *raftConfigurationProgress {
	return s.state.configuration
}

// configurationQuorum 使用最新持久化记录：联合记录要求双多数派，完成记录改用新多数派。
// 稳定版本仍等完成记录提交后发布；否则退役 Leader 丢失最后一次提交通知会卡住旧多数派。
func configurationQuorum(initial RaftConfig, progress *raftConfigurationProgress) raftQuorum {
	if progress == nil {
		return raftQuorum{incoming: initial.Voters}
	}
	if progress.jointIndex != 0 {
		if progress.finalIndex != 0 {
			return raftQuorum{incoming: progress.pending.Voters}
		}
		return raftQuorum{incoming: progress.pending.Voters, outgoing: progress.stable.Voters}
	}
	return raftQuorum{incoming: progress.stable.Voters}
}

// configurationCampaignVoter 允许持有未提交完成记录的旧 voter 恢复复制，仍须新组多数派选票。
// 完成记录提交后旧组即消失，不能继续竞选；候选者自己的票也不能计入新组。
func configurationCampaignVoter(initial RaftConfig, progress *raftConfigurationProgress, id uint64) bool {
	return configurationQuorum(initial, progress).voter(id) || progress != nil && progress.finalIndex != 0 && progress.stable.voter(id)
}

func (n *RaftNode) canCampaign() bool {
	return configurationCampaignVoter(n.config, n.configuration, n.config.NodeID)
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

// supportsConfiguration 只允许初始成员与已提交接纳的编号参与角色变更。
// 地址登记、复制进度及未提交接纳均不能扩大该边界。
func (n *RaftNode) supportsConfiguration(voters, learners []uint64) bool {
	return supportsRaftConfiguration(n.config, n.configuration, voters, learners)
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
	if progress != nil && (!supportsRaftConfiguration(n.config, progress, progress.stable.Voters, progress.stable.Learners) || progress.jointIndex != 0 && !supportsRaftConfiguration(n.config, progress, progress.pending.Voters, progress.pending.Learners)) {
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
	n.refreshReplicationTargets()
	n.read = nil
	// 持有未提交完成记录的旧 Leader 继续复制，提交后退位；恢复竞选仍须新组多数派。
	finishing := n.role == RaftLeader && progress != nil && progress.finalIndex > n.hard.Commit
	if n.role == RaftCandidate || !n.quorum().voter(n.config.NodeID) && !finishing {
		n.follow(0)
	}
	if n.role == RaftLeader {
		last, err := n.storage.LastIndex()
		if err != nil {
			return n.fail(err)
		}
		for id := range n.peers {
			if !n.member(id) && !n.bootstrapReplica(id) {
				delete(n.peers, id)
			}
		}
		for _, id := range n.targets {
			if id != n.config.NodeID && n.peers[id] == nil {
				next := last
				if next != ^uint64(0) {
					next++
				}
				if n.bootstrapReplica(id) {
					next = 1
				}
				n.peers[id] = &raftPeer{next: next}
			}
		}
	}
	return nil
}

// proposeConfiguration 仅供共识核心推进已登记成员的变更，不是公共集群配置入口。
func (n *RaftNode) proposeConfiguration(voters, learners []uint64) (uint64, []RaftMessage, error) {
	data, err := n.configurationData(voters, learners)
	if err != nil {
		return 0, nil, err
	}
	return n.appendConfiguration(RaftEntryConfiguration, data)
}

func (n *RaftNode) configurationData(voters, learners []uint64) ([]byte, error) {
	if err := n.writable(); err != nil {
		return nil, err
	}
	if n.role != RaftLeader {
		return nil, ErrRaftNotLeader
	}
	current := n.config
	if n.configuration != nil {
		if n.configuration.jointIndex != 0 || n.configuration.pendingAdmission != nil {
			return nil, ErrRaftConfigurationInProgress
		}
		current = n.configuration.stable
	}
	data, err := runtimeConfigurationChange(current, voters, learners)
	if err != nil {
		return nil, err
	}
	if !n.supportsConfiguration(voters, learners) {
		return nil, ErrRaftConfigurationUnsupported
	}
	// 退役编号仍保留登记和接纳历史，仅供校验旧日志。不能借普通角色变更恢复其复制资格。
	for _, id := range learners {
		if !current.member(id) {
			return nil, ErrRaftConfigurationConflict
		}
	}
	if err := n.checkLearnerPromotion(current, voters); err != nil {
		return nil, err
	}
	return data, nil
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
	data, err := n.configurationCompletionData()
	if err != nil {
		return 0, nil, err
	}
	return n.appendConfiguration(RaftEntryConfigurationFinal, data)
}

func (n *RaftNode) configurationCompletionData() ([]byte, error) {
	if err := n.writable(); err != nil {
		return nil, err
	}
	if n.role != RaftLeader {
		return nil, ErrRaftNotLeader
	}
	progress := n.configuration
	if progress == nil || progress.jointIndex == 0 || progress.jointIndex > n.hard.Commit || progress.finalIndex != 0 {
		return nil, ErrRaftConfigurationInProgress
	}
	return progress.pending.encode(), nil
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
