package clusterstore

import "errors"

// compactApplied 在驱动串行推进时回收已应用前缀，给后续复制和快照切换保留空间。
// 尚未提交的后缀继续保留，不能用日志末尾替代状态机的应用位置。
func (a *RaftActor) compactApplied() error {
	s := a.storage
	if s == nil || s.journal == nil || a.applied <= s.state.baseIndex || a.applied != a.node.hard.Commit {
		return nil
	}
	if len(s.state.entries) < maxRaftEntries/2 && s.state.bytes < maxRaftLogBytes/2 && s.journal.offset < maxJournalBytes/2 {
		return nil
	}
	err := a.node.Compact(a.store.Snapshot())
	if errors.Is(err, ErrRaftCapacity) || errors.Is(err, ErrJournalCapacity) {
		return nil
	}
	return err
}
