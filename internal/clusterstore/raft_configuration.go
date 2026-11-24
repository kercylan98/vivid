package clusterstore

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sort"
	"unicode/utf8"
)

// raftGroupIdentity 只绑定稳定组名，不随节点或投票配置变化，不提供认证。
func raftGroupIdentity(config RaftConfig) [sha256.Size]byte {
	return sha256.Sum256([]byte("vivid/raft/group/v1\x00" + config.GroupID))
}

// raftConfigurationIdentity 绑定规范化后的版本与成员，成员排列不属于配置差异。
func raftConfigurationIdentity(config RaftConfig) [sha256.Size]byte {
	data := make([]byte, 0, 12+(len(config.Voters)+len(config.Learners))*8)
	data = binary.LittleEndian.AppendUint64(data, config.Version)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(config.Voters)))
	data = binary.LittleEndian.AppendUint16(data, uint16(len(config.Learners)))
	for _, id := range config.Voters {
		data = binary.LittleEndian.AppendUint64(data, id)
	}
	for _, id := range config.Learners {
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
	if config.GroupID == "" || len(config.GroupID) > maxRaftGroupBytes || !utf8.ValidString(config.GroupID) || config.NodeID == 0 || len(config.Voters) == 0 || len(config.Voters) > maxRaftMembers || len(config.Learners) > maxRaftMembers-len(config.Voters) {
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
	config.Learners = append([]uint64(nil), config.Learners...)
	slices.Sort(config.Learners)
	for i, id := range config.Learners {
		if id == 0 || i > 0 && config.Learners[i-1] == id || config.voter(id) {
			return RaftConfig{}, ErrInvalidRaftConfig
		}
		found = found || id == config.NodeID
	}
	if !found {
		return RaftConfig{}, ErrInvalidRaftConfig
	}
	return config, nil
}

func (c RaftConfig) voter(id uint64) bool {
	_, found := slices.BinarySearch(c.Voters, id)
	return found
}

func (c RaftConfig) member(id uint64) bool {
	if c.voter(id) {
		return true
	}
	_, found := slices.BinarySearch(c.Learners, id)
	return found
}

// raftMembers 在构造阶段合并复制目标；纯投票配置复用只读列表，不为每次广播分配。
func raftMembers(config RaftConfig) []uint64 {
	if len(config.Learners) == 0 {
		return config.Voters
	}
	members := make([]uint64, 0, len(config.Voters)+len(config.Learners))
	members = append(members, config.Voters...)
	members = append(members, config.Learners...)
	slices.Sort(members)
	return members
}
