package clusterstore

import (
	"errors"
	"fmt"
	"sync/atomic"
)

const (
	raftSavePrepared uint32 = iota
	raftSavePersisting
	raftSaveCompleted
	raftSaveReleased
)

// raftStorageSave 绑定一次准备；persist 可交给独立执行者，只访问冻结的负载和独占 WAL。
// 准备、读取、发布和关闭仍由存储所有者串行执行，不能并发调用 RaftStorage 的方法。
type raftStorageSave struct {
	journal *Journal
	payload []byte
	change  raftChange
	err     error
	phase   atomic.Uint32
}

func (s *RaftStorage) prepareSave(update RaftUpdate) (*raftStorageSave, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	change, err := s.prepare(update)
	if err != nil {
		return nil, err
	}
	if len(change.entries) == 0 && change.prefix == len(s.state.entries) && change.hard == s.state.hard {
		return nil, nil
	}
	// 编码与变更负载均在准备阶段复制，后续 I/O 不再借用调用方输入或修改已发布日志。
	write := &raftStorageSave{journal: s.journal, payload: encodeRaftUpdate(update), change: change}
	s.pending = write
	return write, nil
}

func (w *raftStorageSave) persist() (err error) {
	if !w.phase.CompareAndSwap(raftSavePrepared, raftSavePersisting) {
		return ErrInvalidRaftUpdate
	}
	completed := false
	defer func() {
		if value := recover(); value != nil {
			w.err = fmt.Errorf("raft persistence panic: %v", value)
		} else if !completed {
			w.err = errors.New("raft persistence exited before completion")
		}
		err = w.err
		// 发布完成后不再访问变更和 WAL，所有者可据此发布状态或关闭存储。
		w.phase.Store(raftSaveCompleted)
	}()
	_, w.err = w.journal.Append(w.payload)
	completed = true
	return w.err
}

func (s *RaftStorage) advanceSave(write *raftStorageSave) error {
	if write == nil || s.pending != write {
		return ErrInvalidRaftUpdate
	}
	if !write.phase.CompareAndSwap(raftSaveCompleted, raftSaveReleased) {
		return ErrRaftStorageBusy
	}
	change, err := write.change, write.err
	s.pending = nil
	write.release()
	if err == nil {
		s.state.install(change)
	} else if !errors.Is(err, ErrJournalCapacity) {
		s.failed = true
	}
	return err
}

func (w *raftStorageSave) release() {
	w.journal, w.payload, w.err = nil, nil, nil
	w.change = raftChange{}
}
