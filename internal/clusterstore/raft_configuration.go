package clusterstore

import (
	"crypto/sha256"
	"encoding/binary"
	"sort"
	"unicode/utf8"
)

// raftGroupIdentity 只绑定稳定组名，不随节点或投票配置变化，不提供认证。
func raftGroupIdentity(config RaftConfig) [sha256.Size]byte {
	return sha256.Sum256([]byte("vivid/raft/group/v1\x00" + config.GroupID))
}

// raftConfigurationIdentity 绑定规范化后的版本与成员，成员排列不属于配置差异。
func raftConfigurationIdentity(config RaftConfig) [sha256.Size]byte {
	data := make([]byte, 0, 8+len(config.Voters)*8)
	data = binary.LittleEndian.AppendUint64(data, config.Version)
	for _, id := range config.Voters {
		data = binary.LittleEndian.AppendUint64(data, id)
	}
	return sha256.Sum256(data)
}

// raftGroupToken 保留当前固定配置的严格通信边界；稳定身份不能单独授予投票或业务准入。
func raftGroupToken(config RaftConfig) [sha256.Size]byte {
	group, configuration := raftGroupIdentity(config), raftConfigurationIdentity(config)
	var data [sha256.Size * 2]byte
	copy(data[:sha256.Size], group[:])
	copy(data[sha256.Size:], configuration[:])
	return sha256.Sum256(data[:])
}

func normalizeRaftConfig(config RaftConfig) (RaftConfig, error) {
	if config.GroupID == "" || len(config.GroupID) > maxRaftGroupBytes || !utf8.ValidString(config.GroupID) || config.NodeID == 0 || len(config.Voters) == 0 || len(config.Voters) > maxRaftVoters {
		return RaftConfig{}, ErrInvalidRaftConfig
	}
	if config.Version == 0 {
		config.Version = 1
	}
	config.Voters = append([]uint64(nil), config.Voters...)
	sort.Slice(config.Voters, func(i, j int) bool { return config.Voters[i] < config.Voters[j] })
	found := false
	for i, id := range config.Voters {
		if id == 0 || i > 0 && config.Voters[i-1] == id {
			return RaftConfig{}, ErrInvalidRaftConfig
		}
		found = found || id == config.NodeID
	}
	if !found {
		return RaftConfig{}, ErrInvalidRaftConfig
	}
	return config, nil
}
