package clusterstore

// checkAdmissionEntries 只在新增接纳的低频边界重放已提交依据，不为普通追加扫描日志。
// 未提交接纳也必须引用本批已提交前缀中的预留，不能先授予角色再由应用流程发现错绑。
func (s *RaftStorage) checkAdmissionEntries(change *raftChange, snapshot []byte) error {
	needed := false
	for _, entry := range change.entries {
		if entry.Type == RaftEntryLearnerAdmission {
			needed = true
			break
		}
	}
	if !needed {
		return nil
	}
	store := &Store{limits: s.config.Storage, manifest: SnapshotIdentity(s.config)}
	if s.state.baseIndex != 0 {
		var err error
		data := snapshot
		if data == nil {
			data, err = s.readSnapshot(s.snapshot, s.state.baseIndex)
			if err != nil {
				return err
			}
		} else {
			data, _, err = splitRaftSnapshot(RaftSnapshot{Index: s.state.baseIndex, Term: s.state.baseTerm, Data: data})
			if err != nil {
				return err
			}
		}
		store, err = Restore(data)
		if err != nil {
			return err
		}
	}
	entries := s.state.entries[:change.prefix]
	for pass := 0; pass < 2; pass++ {
		if pass == 1 {
			entries = change.entries
		}
		for _, entry := range entries {
			if entry.Type == RaftEntryLearnerAdmission {
				r, err := decodeLearnerAdmission(entry.Data)
				if err != nil {
					return err
				}
				if r.revision > change.hard.Commit {
					return ErrRaftIdentity
				}
				if err := checkAdmissionStore(s.config, store, r); err != nil {
					return err
				}
			}
			if entry.Index > change.hard.Commit {
				continue
			}
			var command Command
			if entry.Type == RaftEntryNormal {
				var err error
				command, err = DecodeCommand(entry.Data)
				if err != nil {
					return err
				}
			}
			if _, err := store.Apply(entry.Index, command); err != nil {
				return err
			}
		}
	}
	return nil
}
