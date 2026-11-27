package clusterstore

import "slices"

// prepareBootstrapReplicas 仅从已提交、已应用且锚定的登记准备接收目标。
// 初始成员退出后不能因登记仍存在而重新接纳；待接纳副本自身也不驱动其他副本。
func (n *RaftNode) prepareBootstrapReplicas(store *Store) ([]uint64, error) {
	if n.bootstrapping() || len(n.config.Registration) == 0 {
		return nil, nil
	}
	record, exists := store.records[memberRegistrationKey]
	if !exists || record.Revision == 0 || record.Revision > store.Index() || store.Index() > n.hard.Commit {
		return nil, ErrInvalidRaftBootstrap
	}
	if err := checkInitialRegistration(n.config, record.Value); err != nil {
		return nil, err
	}
	members, err := decodeRegisteredMembers(record.Value)
	if err != nil {
		return nil, err
	}
	var targets []uint64
	for _, member := range members {
		if !n.config.member(member.ID) && n.configuration.admission(member.ID) == nil {
			targets = append(targets, member.ID)
		}
	}
	return targets, nil
}

// publishBootstrapReplicas 与完整路由表在同一串行交接中发布，不发送消息或改变成员角色。
// 进度每目标一个，目标总数受登记上限约束；普通应用不重复构造。
func (n *RaftNode) publishBootstrapReplicas(targets []uint64) {
	n.bootstrap = targets
	n.bootstrapNext = 0
	n.refreshReplicationTargets()
	for id := range n.peers {
		if !n.member(id) && !n.bootstrapReplica(id) {
			delete(n.peers, id)
		}
	}
	if n.role == RaftLeader {
		for _, id := range n.bootstrap {
			if n.bootstrapReplica(id) && n.peers[id] == nil {
				n.peers[id] = &raftPeer{next: 1}
			}
		}
	}
}

func (n *RaftNode) refreshReplicationTargets() {
	n.targets = n.members
	if len(n.bootstrap) != 0 {
		// 配置成员先发送，待接纳目标不能占用本轮的优先发送位置。
		n.targets = slices.Clone(n.members)
		for _, id := range n.bootstrap {
			if n.bootstrapReplica(id) && !n.member(id) {
				n.targets = append(n.targets, id)
			}
		}
	}
}

func (n *RaftNode) bootstrapReplica(id uint64) bool {
	_, found := slices.BinarySearch(n.bootstrap, id)
	return found && n.configuration.admission(id) == nil
}

// validBootstrapResponse 在任期观察前检查全部批次身份；接收副本无权发起共识活动。
func (n *RaftNode) validBootstrapResponse(m RaftMessage) bool {
	if n.role != RaftLeader || m.Term != n.hard.Term {
		return false
	}
	peer := n.peers[m.From]
	if peer == nil || peer.request == 0 || m.Request != peer.request || m.Index != peer.previous {
		return false
	}
	if peer.snapshot {
		return m.Type == RaftSnapshotResponse && (m.Reject || m.Match == peer.sent)
	}
	return m.Type == RaftAppendResponse && (m.Reject || m.Match == peer.sent)
}

// admitWrite 限制当前拥有的编码帧；待接纳目标不可耗尽原组发送所需的额度。
// 总额度仅够一个最大包时暂停引导写出，仍可完成原组通信；默认额度可同时容纳两者。
func (a *RaftActor) admitWrite(id, size uint64) bool {
	if size > a.opts.MaxPendingBytes-a.pendingBytes {
		return false
	}
	if !a.node.bootstrapReplica(id) {
		return true
	}
	limit := a.opts.MaxPendingBytes - maxRaftPacketBytes
	return a.bootstrapBytes <= limit && size <= limit-a.bootstrapBytes
}
