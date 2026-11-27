package clusterstore

import (
	"errors"
	"slices"
)

var ErrRaftConfigurationInProgress = errors.New("raft configuration change is already in progress")

// raftConfigurationProgress 只校验日志序列，不改变运行时投票权或启动身份。
// 准备时复制，刷盘成功后与日志一同发布；成员列表来自独立解码，发布后不可修改。
type raftConfigurationProgress struct {
	stable           RaftConfig
	pending          raftConfigurationChange
	jointIndex       uint64
	finalIndex       uint64
	admitted         []raftLearnerAdmission // 已提交接纳的不可变历史，移除不释放编号
	pendingAdmission *raftLearnerAdmission
}

// prepareConfiguration 只处理新增配置及单个在途记录，不为普通追加扫描历史日志。
// 完成条目提交前保留预留；冲突只能撤销未提交部分，已完成版本不会被后缀替换回退。
func (s *RaftStorage) prepareConfiguration(change *raftChange) (*raftConfigurationProgress, error) {
	previous := s.state.configuration
	progress := raftConfigurationProgress{stable: s.config}
	if previous != nil {
		progress = *previous
	}
	modified := false
	retained := s.state.baseIndex + uint64(change.prefix)
	if progress.pendingAdmission != nil && progress.pendingAdmission.index > retained {
		progress.pendingAdmission = nil
		modified = true
	}
	if progress.jointIndex > retained {
		progress.pending = raftConfigurationChange{}
		progress.jointIndex, progress.finalIndex = 0, 0
		modified = true
	} else if progress.finalIndex > retained {
		progress.finalIndex = 0
		modified = true
	}
	modified = progress.commit(change.hard.Commit) || modified
	for _, entry := range change.entries {
		if entry.Type == RaftEntryNormal {
			continue
		}
		if err := progress.accept(entry, change.hard.Commit, s.config); err != nil {
			return nil, err
		}
		modified = true
	}
	if !modified {
		return previous, nil
	}
	if progress.jointIndex == 0 && progress.pendingAdmission == nil && progress.stable.Version == s.config.Version {
		return nil, nil
	}
	return &progress, nil
}

func (p *raftConfigurationProgress) accept(entry RaftEntry, commit uint64, initial RaftConfig) error {
	if entry.Type == RaftEntryLearnerAdmission {
		if p.jointIndex != 0 || p.pendingAdmission != nil {
			return ErrRaftConfigurationInProgress
		}
		r, err := decodeLearnerAdmission(entry.Data)
		if err != nil {
			return err
		}
		if r.term != entry.Term || r.revision >= entry.Index || r.applied >= entry.Index || p.admission(r.reservation.ID) != nil {
			return ErrRaftConfigurationConflict
		}
		if err := r.check(initial, p.stable); err != nil {
			return err
		}
		r.index = entry.Index
		p.pendingAdmission = &r
		p.commit(commit)
		return nil
	}
	if p.pendingAdmission != nil {
		return ErrRaftConfigurationInProgress
	}
	record, err := decodeRaftConfigurationChange(entry.Data)
	if err != nil {
		return err
	}
	switch entry.Type {
	case RaftEntryConfiguration:
		if p.jointIndex != 0 {
			return ErrRaftConfigurationInProgress
		}
		if err := record.checkConfiguration(p.stable); err != nil {
			return err
		}
		p.pending, p.jointIndex = record, entry.Index
	case RaftEntryConfigurationFinal:
		// 落后副本可同批收到两阶段；只要求此次提交位置已覆盖联合条目。
		if p.jointIndex == 0 || p.finalIndex != 0 || commit < p.jointIndex || !sameRaftConfigurationChange(p.pending, record) {
			return ErrRaftConfigurationConflict
		}
		p.finalIndex = entry.Index
	default:
		return ErrInvalidRaftUpdate
	}
	p.commit(commit)
	return nil
}

func (p *raftConfigurationProgress) commit(index uint64) bool {
	if p.pendingAdmission != nil && p.pendingAdmission.index <= index {
		r := *p.pendingAdmission
		p.stable.Version, p.stable.Learners = r.change.Version, r.change.Learners
		r.change = raftConfigurationChange{Version: r.change.Version} // 历史只保留版本，避免保留各次完整角色表。
		p.admitted = append(append([]raftLearnerAdmission(nil), p.admitted...), r)
		p.pendingAdmission = nil
		return true
	}
	if p.finalIndex == 0 || p.finalIndex > index {
		return false
	}
	p.stable.Version, p.stable.Voters, p.stable.Learners = p.pending.Version, p.pending.Voters, p.pending.Learners
	p.pending = raftConfigurationChange{}
	p.jointIndex, p.finalIndex = 0, 0
	return true
}

func sameRaftConfigurationChange(a, b raftConfigurationChange) bool {
	return a.Group == b.Group && a.Previous == b.Previous && a.Version == b.Version && slices.Equal(a.Voters, b.Voters) && slices.Equal(a.Learners, b.Learners)
}
