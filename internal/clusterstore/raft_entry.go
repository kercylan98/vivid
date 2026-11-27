package clusterstore

import "errors"

var ErrRaftConfigurationUnsupported = errors.New("raft configuration changes are not supported by the current runtime")

type RaftEntryType uint8

const (
	RaftEntryNormal             RaftEntryType = iota // 空负载为共识空操作，其余负载由业务状态机解释
	RaftEntryConfiguration                           // 进入联合配置，应用时仅推进位置，不执行业务命令
	RaftEntryConfigurationFinal                      // 完成同一次变更，提交后才允许接纳下一次配置记录
	RaftEntryLearnerAdmission                        // 只追加Learner，投票集合不变，提交后生效
)

// validRaftEntry 只校验条目格式，不判断配置前置条件、追赶进度或多数派授权。
func validRaftEntry(entry RaftEntry) bool {
	if len(entry.Data) > maxRaftEntryBytes {
		return false
	}
	switch entry.Type {
	case RaftEntryNormal:
		return true
	case RaftEntryConfiguration, RaftEntryConfigurationFinal:
		_, err := decodeRaftConfigurationChange(entry.Data)
		return err == nil
	case RaftEntryLearnerAdmission:
		_, err := decodeLearnerAdmission(entry.Data)
		return err == nil
	}
	return false
}

// ConfigurationIndex 返回配置快照基准或保留日志中的首个配置位置，0 表示没有。
// 位置包含尚未提交的配置，不代表已发布的稳定配置版本。
func (s *RaftStorage) ConfigurationIndex() (uint64, error) {
	if err := s.available(); err != nil {
		return 0, err
	}
	return s.state.configurationIndex(), nil
}

func (s *raftPersistentState) configurationIndex() uint64 {
	if s.baseConfiguration != nil {
		return s.baseIndex
	}
	for _, entry := range s.entries {
		if entry.Type != RaftEntryNormal {
			return entry.Index
		}
	}
	return 0
}

// checkSnapshotConfiguration 防止仅含业务状态的快照抹去尚未应用的配置记录。
func (s *raftPersistentState) checkSnapshotConfiguration(index uint64) error {
	if configuration := s.configurationIndex(); configuration != 0 && configuration <= index {
		return ErrRaftConfigurationUnsupported
	}
	return nil
}
