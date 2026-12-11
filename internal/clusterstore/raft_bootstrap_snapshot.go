package clusterstore

import "errors"

// snapshotSource 只为尚未认识的后接纳voter开放一次快照接收，不发布成员或投票权。
// 首块配置须包含其已提交接纳历史，并保留本地已提交配置；沿用可信、非Byzantine模型。
// 元数据及组token不提供认证或可独立验证的多数派证书。
func (n *RaftNode) snapshotSource(id uint64, snapshot RaftSnapshot) string {
	if id == n.config.NodeID || n.member(id) || n.config.member(id) || n.configuration.admission(id) != nil || snapshot.Index <= n.hard.Commit {
		return ""
	}
	progress, err := n.storage.snapshotConfiguration(snapshot)
	if err != nil || progress == nil || !configurationQuorum(n.config, progress).voter(id) || !supportsRaftConfiguration(n.config, progress, progress.stable.Voters, progress.stable.Learners) || progress.jointIndex != 0 && !supportsRaftConfiguration(n.config, progress, progress.pending.Voters, progress.pending.Learners) {
		return ""
	}
	if admission := progress.admission(id); admission != nil {
		return admission.reservation.Address
	}
	return ""
}

// prepareBootstrapSnapshot 仅为后接纳Leader首次引导未确认的目标准备足够新的已应用快照。
// 不要求调用方手工压缩；只在初次配置历史或登记超出快照时执行，不随普通心跳重复压缩。
func (a *RaftActor) prepareBootstrapSnapshot() error {
	n := a.node
	if a.storage == nil || n.config.member(n.config.NodeID) || len(n.bootstrap) == 0 || a.applied != n.hard.Commit {
		return nil
	}
	needed := false
	for _, id := range n.bootstrap {
		if peer := n.peers[id]; n.bootstrapReplica(id) && peer != nil && peer.match == 0 {
			needed = true
			break
		}
	}
	if !needed {
		return nil
	}
	base := a.storage.state.baseConfiguration
	if a.storage.state.baseIndex >= a.registrationRevision && configurationQuorum(n.config, base).voter(n.config.NodeID) {
		return nil
	}
	committed, err := a.storage.configurationAt(a.applied)
	if err != nil || !configurationQuorum(n.config, committed).voter(n.config.NodeID) {
		return err // 未提交晋升不能作为引导依据，等待配置提交后再驱动。
	}
	err = n.Compact(a.store.Snapshot())
	if errors.Is(err, ErrRaftCapacity) || errors.Is(err, ErrJournalCapacity) {
		return nil // 自动维护暂时无法容纳时继续原组心跳，后续驱动再准备快照。
	}
	return err
}
