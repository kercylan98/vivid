package clusterstore

// raftElection 绑定一次竞选或当选；自投票与空操作落盘后才发布新的权限。
type raftElection struct {
	raftPersistence
	last, logTerm uint64
	campaign      bool
}

func (n *RaftNode) campaignUpdate() (RaftHardState, uint64, uint64, []RaftEntry, error) {
	if err := n.available(); err != nil {
		return RaftHardState{}, 0, 0, nil, err
	}
	if !n.quorum().voter(n.config.NodeID) {
		return RaftHardState{}, 0, 0, nil, ErrRaftNotVoter
	}
	if n.pending != nil {
		return RaftHardState{}, 0, 0, nil, ErrRaftStorageBusy
	}
	if n.role == RaftLeader {
		return RaftHardState{}, 0, 0, nil, ErrInvalidRaftUpdate
	}
	hard := n.hard
	hard.Term = max(hard.Term, n.termHint)
	if hard.Term == ^uint64(0) {
		return hard, 0, 0, nil, ErrRaftExhausted
	}
	hard.Term++
	hard.Vote = n.config.NodeID
	last, err := n.storage.LastIndex()
	if err != nil {
		return hard, 0, 0, nil, n.fail(err)
	}
	term, err := n.storage.Term(last)
	if err != nil {
		return hard, 0, 0, nil, n.fail(err)
	}
	var entries []RaftEntry
	if n.quorum().single(n.config.NodeID) {
		if last == ^uint64(0) {
			return hard, 0, 0, nil, n.fail(ErrRaftExhausted)
		}
		// 单投票组自投票即构成多数派，任期与空操作提交可以原子保存。
		hard.Commit = last + 1
		entries = []RaftEntry{{Index: last + 1, Term: hard.Term}}
	}
	return hard, last, term, entries, nil
}

func (n *RaftNode) prepareCampaign() (*raftElection, error) {
	hard, last, term, entries, err := n.campaignUpdate()
	if err != nil {
		return nil, err
	}
	election := &raftElection{last: last, logTerm: term, campaign: true}
	if err := n.preparePersistence(&election.raftPersistence, hard, entries); err != nil {
		return nil, err
	}
	n.follow(0) // 放弃此前竞选；本轮 Candidate 与自投票仍等待持久化发布。
	return election, nil
}

func (n *RaftNode) campaignMessages(last, term uint64) ([]RaftMessage, error) {
	n.role, n.leader = RaftCandidate, 0
	n.votes = map[uint64]bool{n.config.NodeID: true}
	if n.quorum().single(n.config.NodeID) {
		return n.leaderMessages(last)
	}
	var messages []RaftMessage
	for _, id := range n.members {
		if !n.quorum().voter(id) {
			continue
		}
		if id != n.config.NodeID {
			messages = append(messages, n.message(RaftVoteRequest, id, 0, last, term))
		}
	}
	return messages, nil
}

func (n *RaftNode) electionVote(m RaftMessage) bool {
	if n.role != RaftCandidate || m.Reject || !n.quorum().voter(m.From) {
		return false
	}
	n.votes[m.From] = true
	return n.quorum().result(n.votes) == raftVoteWon
}

func (n *RaftNode) leaderUpdate() (RaftHardState, uint64, []RaftEntry, error) {
	last, err := n.storage.LastIndex()
	if err != nil {
		return n.hard, 0, nil, n.fail(err)
	}
	if last == ^uint64(0) {
		return n.hard, 0, nil, n.fail(ErrRaftExhausted)
	}
	hard := n.hard
	if n.quorum().single(n.config.NodeID) {
		hard.Commit = last + 1
	}
	return hard, last, []RaftEntry{{Index: last + 1, Term: hard.Term}}, nil
}

func (n *RaftNode) prepareElection(m RaftMessage) (*raftElection, error) {
	if err := n.available(); err != nil {
		return nil, err
	}
	if !n.validMessage(m) || m.Type != RaftVoteResponse || m.Term != n.hard.Term || n.termHint > n.hard.Term {
		return nil, ErrInvalidRaftMessage
	}
	if n.pending != nil {
		return nil, ErrRaftStorageBusy
	}
	if !n.electionVote(m) {
		return nil, nil
	}
	hard, last, entries, err := n.leaderUpdate()
	if err != nil {
		return nil, err
	}
	election := &raftElection{last: last}
	if err := n.preparePersistence(&election.raftPersistence, hard, entries); err != nil {
		return nil, n.fail(err)
	}
	return election, nil
}

func (n *RaftNode) advanceElection(election *raftElection) ([]RaftMessage, error) {
	if election == nil {
		return nil, ErrInvalidRaftUpdate
	}
	if err := n.advancePersistence(&election.raftPersistence); err != nil {
		return nil, err
	}
	if election.revoked || n.termHint > n.hard.Term {
		return nil, nil // 保存结果仍有效，迟到完成不能复活已失效的竞选或 Leader。
	}
	if election.campaign {
		return n.campaignMessages(election.last, election.logTerm)
	}
	if n.role != RaftCandidate {
		return nil, nil
	}
	return n.leaderMessages(election.last)
}

func (n *RaftNode) leaderMessages(last uint64) ([]RaftMessage, error) {
	n.role, n.leader = RaftLeader, n.config.NodeID
	n.votes = nil
	n.peers = make(map[uint64]*raftPeer)
	for _, id := range n.targets {
		if id != n.config.NodeID {
			next := last + 1
			if n.bootstrapReplica(id) {
				next = 1 // 新任期重新确认，不继承旧 Leader 或旧进程的追平位置。
			}
			n.peers[id] = &raftPeer{next: next}
		}
	}
	if err := n.advanceCommit(); err != nil {
		return nil, err
	}
	return n.broadcast()
}
