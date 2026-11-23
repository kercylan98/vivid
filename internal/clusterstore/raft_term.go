package clusterstore

// prepareTermResponse 只接纳响应中的更高任期，不把旧响应作为新任期的投票、复制或读取确认。
func (n *RaftNode) prepareTermResponse(m RaftMessage) (*raftPersistence, error) {
	if err := n.available(); err != nil {
		return nil, err
	}
	if !n.validMessage(m) || !raftResponseType(m.Type) || max(m.Term, n.termHint) <= n.hard.Term {
		return nil, ErrInvalidRaftMessage
	}
	if n.pending != nil {
		return nil, ErrRaftStorageBusy
	}
	hard := n.hard
	hard.Term, hard.Vote = max(m.Term, n.termHint), 0
	n.termHint = hard.Term
	n.follow(0) // 立即撤销旧角色；任期发布仍等待刷盘完成。
	persistence := new(raftPersistence)
	if err := n.preparePersistence(persistence, hard, nil); err != nil {
		return nil, err
	}
	return persistence, nil
}

func raftResponseType(kind RaftMessageType) bool {
	switch kind {
	case RaftVoteResponse, RaftAppendResponse, RaftReadResponse:
		return true
	}
	return false
}
