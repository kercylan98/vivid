package clusterstore

import "sync/atomic"

// raftPersistence 绑定一次硬状态与日志变更；后台只访问冻结批次，邮箱负责发布完成。
type raftPersistence struct {
	storage *RaftStorage
	metrics *raftStorageMetrics
	write   *raftStorageSave
	hard    RaftHardState
	phase   atomic.Uint32
	revoked bool // 仅由邮箱标记；持久化完成不能据此重新授予已撤销的权限。
}

func (n *RaftNode) persistenceStorage() (*RaftStorage, *raftStorageMetrics) {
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

func (n *RaftNode) preparePersistence(p *raftPersistence, hard RaftHardState, entries []RaftEntry) error {
	storage, collector := n.persistenceStorage()
	if storage == nil || n.pending != nil {
		return ErrRaftStorageBusy
	}
	write, err := storage.prepareSave(RaftUpdate{HardState: hard, Entries: entries})
	if err != nil {
		return n.saveError(err)
	}
	p.storage, p.metrics, p.write, p.hard = storage, collector, write, hard
	n.pending = p
	return nil
}

func (p *raftPersistence) persist() error {
	if !p.phase.CompareAndSwap(raftSavePrepared, raftSavePersisting) {
		return ErrInvalidRaftUpdate
	}
	defer p.phase.Store(raftSaveCompleted)
	if p.metrics != nil {
		return p.metrics.persist(p.persistWrite)
	}
	return p.persistWrite()
}

func (p *raftPersistence) persistWrite() error {
	if p.write == nil {
		return nil // 重复授票或已匹配心跳可能不产生新的 WAL 记录。
	}
	return p.write.persist()
}

func (n *RaftNode) advancePersistence(p *raftPersistence) error {
	if p == nil || n.pending != p {
		return ErrInvalidRaftUpdate
	}
	if p.phase.Load() != raftSaveCompleted {
		return ErrRaftStorageBusy
	}
	var err error
	if p.write != nil {
		err = p.storage.advanceSave(p.write)
	}
	if err == ErrRaftStorageBusy {
		return err
	}
	n.pending = nil
	p.phase.Store(raftSaveReleased)
	p.storage, p.metrics = nil, nil // 旧完成对象不继续保留 WAL、状态机或指标提供者。
	if err != nil {
		return n.saveError(err)
	}
	n.hard = p.hard
	return n.refreshConfiguration()
}

// observePersistence 只撤销旧角色，不授票、不应答，也不提前发布新任期。
// 即使入口队列满，仍保留最高任期提示；下次可写操作先持久化该提示再推进协议。
func (n *RaftNode) observePersistence(message RaftMessage) bool {
	if n.pending == nil || !n.validMessage(message) {
		return false
	}
	term := max(n.hard.Term, n.pending.hard.Term, n.termHint)
	if message.Term < term {
		return false
	}
	if message.Term > term {
		n.pending.revoked = true
		n.termHint = max(n.termHint, message.Term)
		n.follow(0)
		return true
	}
	if message.Type == RaftAppendRequest || message.Type == RaftSnapshotRequest || message.Type == RaftReadRequest {
		n.pending.revoked = true
		n.follow(message.From)
		return true
	}
	return false
}

func (n *RaftNode) writable() error {
	if err := n.available(); err != nil {
		return err
	}
	if n.pending != nil {
		return ErrRaftStorageBusy
	}
	return n.observeTerm(n.termHint)
}
