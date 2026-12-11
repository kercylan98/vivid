package clusterstore

// raftProposal 绑定一次本地追加，完成持久化后才能推进提交与广播。
type raftProposal struct {
	raftPersistence
	index uint64
}

func (n *RaftNode) prepareProposal(data []byte) (*raftProposal, error) {
	if err := n.writable(); err != nil {
		return nil, err
	}
	if n.role != RaftLeader {
		return nil, ErrRaftNotLeader
	}
	if len(data) == 0 || len(data) > maxRaftEntryBytes {
		return nil, ErrInvalidRaftUpdate
	}
	storage, _ := n.persistenceStorage()
	if storage == nil {
		return nil, ErrInvalidRaftUpdate
	}
	last, err := storage.LastIndex()
	if err != nil {
		return nil, n.fail(err)
	}
	if last == ^uint64(0) {
		return nil, ErrRaftExhausted
	}
	hard := n.hard
	if n.quorum().single(n.config.NodeID) {
		hard.Commit = last + 1
	}
	proposal := &raftProposal{index: last + 1}
	if err := n.preparePersistence(&proposal.raftPersistence, hard, []RaftEntry{{Index: last + 1, Term: hard.Term, Data: data}}); err != nil {
		return nil, err
	}
	return proposal, nil
}

func (n *RaftNode) advanceProposal(proposal *raftProposal) (uint64, []RaftMessage, error) {
	if proposal == nil {
		return 0, nil, ErrInvalidRaftUpdate
	}
	if err := n.advancePersistence(&proposal.raftPersistence); err != nil {
		return 0, nil, err
	}
	if n.role != RaftLeader || n.termHint > n.hard.Term {
		return proposal.index, nil, ErrRaftNotLeader
	}
	if err := n.advanceCommit(); err != nil {
		return proposal.index, nil, err
	}
	messages, err := n.broadcast()
	return proposal.index, messages, err
}
