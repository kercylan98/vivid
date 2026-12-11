package clusterstore

// raftCommit 绑定已接纳多数派确认的提交；后续任期变化不能撤销这份提交资格。
type raftCommit struct {
	raftPersistence
}

func (n *RaftNode) prepareCommit(m RaftMessage) (*raftCommit, []RaftMessage, error) {
	if err := n.available(); err != nil {
		return nil, nil, err
	}
	if !n.validMessage(m) || m.Type != RaftAppendResponse || m.Term != n.hard.Term || n.termHint > n.hard.Term {
		return nil, nil, ErrInvalidRaftMessage
	}
	if n.pending != nil {
		return nil, nil, ErrRaftStorageBusy
	}
	peer, out, err := n.acknowledgeAppend(m)
	if err != nil || peer == nil {
		return nil, out, err
	}
	index, err := n.commitIndex()
	if err != nil {
		return nil, nil, err
	}
	if index == n.hard.Commit {
		out, err = n.afterAppendResponse(m.From, false)
		return nil, out, err
	}
	hard := n.hard
	hard.Commit = index
	commit := new(raftCommit)
	if err := n.preparePersistence(&commit.raftPersistence, hard, nil); err != nil {
		return nil, nil, err
	}
	return commit, nil, nil
}

func (n *RaftNode) advanceCommitSave(commit *raftCommit) ([]RaftMessage, error) {
	if commit == nil {
		return nil, ErrInvalidRaftUpdate
	}
	if err := n.advancePersistence(&commit.raftPersistence); err != nil {
		return nil, err
	}
	if n.role != RaftLeader || n.termHint > n.hard.Term {
		return nil, nil // 提交位置仍发布并交给状态机，旧 Leader 不再广播。
	}
	return n.broadcast()
}
