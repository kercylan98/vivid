package clusterstore

// raftProposal 只绑定一次本地追加；持久化执行者不访问共识状态，完成后由原所有者接纳。
type raftProposal struct {
	storage *RaftStorage
	metrics *raftStorageMetrics
	write   *raftStorageSave
	hard    RaftHardState
	index   uint64
}

func (n *RaftNode) proposalStorage() (*RaftStorage, *raftStorageMetrics) {
	switch storage := n.storage.(type) {
	case *RaftStorage:
		return storage, nil
	case *raftStorageMetrics:
		if disk, ok := storage.raftNodeStorage.(*RaftStorage); ok {
			return disk, storage
		}
	}
	return nil, nil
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
	storage, collector := n.proposalStorage()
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
	if len(n.config.Voters) == 1 {
		hard.Commit = last + 1
	}
	write, err := storage.prepareSave(RaftUpdate{HardState: hard, Entries: []RaftEntry{{Index: last + 1, Term: hard.Term, Data: data}}})
	if err != nil {
		return nil, err
	}
	proposal := &raftProposal{storage: storage, metrics: collector, write: write, hard: hard, index: last + 1}
	n.proposal = proposal
	return proposal, nil
}

func (p *raftProposal) persist() error {
	if p.metrics != nil {
		return p.metrics.persist(p.write.persist)
	}
	return p.write.persist()
}

func (n *RaftNode) advanceProposal(proposal *raftProposal) (uint64, []RaftMessage, error) {
	if proposal == nil || n.proposal != proposal {
		return 0, nil, ErrInvalidRaftUpdate
	}
	err := proposal.storage.advanceSave(proposal.write)
	if err == ErrRaftStorageBusy {
		return 0, nil, err
	}
	n.proposal = nil
	proposal.storage, proposal.metrics = nil, nil // 旧完成对象不继续保留 WAL、状态机或指标提供者。
	if err != nil {
		return 0, nil, n.saveError(err)
	}
	n.hard = proposal.hard
	if n.role != RaftLeader || n.termHint > n.hard.Term {
		return proposal.index, nil, ErrRaftNotLeader
	}
	if err := n.advanceCommit(); err != nil {
		return proposal.index, nil, err
	}
	messages, err := n.broadcast()
	return proposal.index, messages, err
}

// observeProposal 校验完整共识消息后只撤销旧角色，不授票、不应答，也不提前发布新任期。
// 即使入口队列满，仍保留最高任期提示；下次可写操作先持久化该提示再推进协议。
func (n *RaftNode) observeProposal(message RaftMessage) bool {
	if n.proposal == nil || !n.validMessage(message) || message.Term < n.hard.Term {
		return false
	}
	if message.Term > n.hard.Term {
		n.termHint = max(n.termHint, message.Term)
		n.follow(0)
		return true
	}
	if message.Type == RaftAppendRequest || message.Type == RaftSnapshotRequest || message.Type == RaftReadRequest {
		n.follow(message.From)
		return true
	}
	return false
}

func (n *RaftNode) writable() error {
	if err := n.available(); err != nil {
		return err
	}
	if n.proposal != nil {
		return ErrRaftStorageBusy
	}
	return n.observeTerm(n.termHint)
}
