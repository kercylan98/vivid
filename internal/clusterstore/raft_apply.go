package clusterstore

import "errors"

// replayRaftStore 先恢复压缩快照，再顺序消费已提交日志；未提交后缀不会进入状态机。
// 比较失败和容量不足是已经执行的业务结果，格式错误则保留已应用前缀并停止。
// 配置序列和投票权由存储及核心校验、发布，此处仅校验记录格式并推进统一应用位置。
func replayRaftStore(node *RaftNode, store *Store, applied func(RaftEntry, Result)) (*Store, error) {
	if store.index == 0 && len(store.records) == 0 {
		store.limits = node.config.Storage
		store.manifest = SnapshotIdentity(node.config)
	}
	if store.storagePolicy() != node.config.Storage.Effective() || store.manifest != SnapshotIdentity(node.config) {
		return store, ErrRaftIdentity
	}
	for {
		entries, err := node.Committed(store.Index())
		if errors.Is(err, ErrRaftCompacted) {
			snapshot, err := node.Snapshot()
			if err != nil {
				return store, err
			}
			base, term, err := node.storage.LogBase()
			if err != nil {
				return store, err
			}
			if snapshot.Index != base || snapshot.Term != term || snapshot.Index <= store.Index() || snapshot.Index > node.hard.Commit {
				return store, ErrInvalidSnapshot
			}
			data, _, err := splitRaftSnapshot(snapshot)
			if err != nil {
				return store, err
			}
			restored, err := Restore(data)
			if err != nil {
				return store, err
			}
			if restored.Index() != snapshot.Index {
				return store, ErrInvalidSnapshot
			}
			if err := checkStoreRegistration(node.config, restored); err != nil {
				return store, err
			}
			snapshotProgress, err := node.storage.snapshotConfiguration(snapshot)
			if err != nil {
				return store, err
			}
			if err := checkAdmissionSnapshot(node.config, restored, snapshotProgress); err != nil {
				return store, err
			}
			store = restored
			continue
		}
		if err == nil && len(entries) == 0 && node.config.bootstrapping() {
			err = checkStoreRegistration(node.config, store)
		}
		if err != nil || len(entries) == 0 {
			return store, err
		}
		for _, entry := range entries {
			var command Command
			var err error
			switch entry.Type {
			case RaftEntryNormal:
				command, err = DecodeCommand(entry.Data)
				if err == nil && command.Operation == RegisterMembers {
					err = checkInitialRegistration(node.config, command.Value)
				}
				if err == nil && command.Operation == ReserveLearner {
					err = checkLearnerReservationIdentity(node.config, command.Value)
				}
			case RaftEntryConfiguration, RaftEntryConfigurationFinal:
				// 正文必须是配置；不尝试业务解码，也不从内容前缀猜测用途。
				_, err = decodeRaftConfigurationChange(entry.Data)
			case RaftEntryLearnerAdmission:
				r, decodeErr := decodeLearnerAdmission(entry.Data)
				err = decodeErr
				if err == nil {
					err = checkAdmissionStore(node.config, store, r)
				}
			default:
				return store, ErrInvalidRaftState
			}
			if err != nil {
				return store, err
			}
			result, err := store.Apply(entry.Index, command)
			if err != nil {
				return store, err
			}
			if applied != nil {
				applied(entry, result)
			}
		}
	}
}
