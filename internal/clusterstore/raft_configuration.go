package clusterstore

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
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

// raftGroupToken 绑定初始配置及地址锚点，不随已登记成员的运行期角色变化。
// 稳定身份不能单独授予投票或业务准入，指纹也不提供认证。
func raftGroupToken(config RaftConfig) [sha256.Size]byte {
	group, configuration := raftGroupIdentity(config), raftConfigurationIdentity(config)
	var data [sha256.Size * 2]byte
	copy(data[:sha256.Size], group[:])
	copy(data[sha256.Size:], configuration[:])
	if len(config.Registration) == 0 && !customStoragePolicy(config.Storage) && config.Manifest == [32]byte{} {
		return sha256.Sum256(data[:])
	}
	command, _ := RegisterMembersCommand(0, config.Registration)
	hash := sha256.New()
	hash.Write(data[:])
	if len(config.Registration) != 0 {
		hash.Write(command.Value)
	}
	if customStoragePolicy(config.Storage) {
		hash.Write(encodeStoragePolicy(config.Storage))
	}
	if config.Manifest != [32]byte{} {
		hash.Write(config.Manifest[:])
	}
	var token [sha256.Size]byte
	hash.Sum(token[:0])
	return token
}

func normalizeRaftConfig(config RaftConfig) (RaftConfig, error) {
	if config.Storage.Validate() != nil {
		return RaftConfig{}, ErrInvalidRaftConfig
	}
	if customStoragePolicy(config.Storage) {
		config.Storage = config.Storage.Effective()
	} else {
		config.Storage = RaftConfig{}.Storage
	}
	if config.GroupID == "" || len(config.GroupID) > maxRaftGroupBytes || !utf8.ValidString(config.GroupID) || config.NodeID == 0 {
		return RaftConfig{}, ErrInvalidRaftConfig
	}
	if config.Version == 0 {
		config.Version = 1
	}
	var err error
	config.Voters, config.Learners, err = normalizeRaftMembers(config.Voters, config.Learners)
	if err != nil || !config.member(config.NodeID) && !config.bootstrapping() {
		return RaftConfig{}, ErrInvalidRaftConfig
	}
	if len(config.Registration) != 0 {
		command, err := RegisterMembersCommand(0, config.Registration)
		if err != nil || config.Version == 1 && len(config.Registration) != len(config.Voters)+len(config.Learners) {
			return RaftConfig{}, ErrInvalidRaftConfig
		}
		config.Registration, _ = decodeRegisteredMembers(command.Value)
		for _, id := range raftMembers(config) {
			if _, found := slices.BinarySearchFunc(config.Registration, id, func(member RegisteredMember, id uint64) int {
				if member.ID < id {
					return -1
				}
				if member.ID > id {
					return 1
				}
				return 0
			}); !found {
				return RaftConfig{}, ErrInvalidRaftConfig
			}
		}
	}
	if config.bootstrapping() {
		bootstrap := *config.Bootstrap
		if config.Version != 1 || config.member(config.NodeID) || len(config.Registration) == 0 || !validMemberAddress(bootstrap.Address) || !validMemberDataCenter(bootstrap.DataCenter) || bootstrap.Revision == 0 || bootstrap.Digest == [sha256.Size]byte{} {
			return RaftConfig{}, ErrInvalidRaftBootstrap
		}
		for _, member := range config.Registration {
			if member.Address == bootstrap.Address {
				return RaftConfig{}, ErrInvalidRaftBootstrap
			}
		}
		config.Bootstrap = &bootstrap
	}
	return config, nil
}

// normalizeRaftMembers 只处理目标成员，不要求当前节点继续属于目标配置。
func normalizeRaftMembers(voters, learners []uint64) ([]uint64, []uint64, error) {
	if !validRaftMemberCount(len(voters), len(learners)) {
		return nil, nil, ErrInvalidRaftConfig
	}
	voters, learners = append([]uint64(nil), voters...), append([]uint64(nil), learners...)
	slices.Sort(voters)
	slices.Sort(learners)
	if !validRaftMembers(voters, learners) {
		return nil, nil, ErrInvalidRaftConfig
	}
	return voters, learners, nil
}

func validRaftMemberCount(voters, learners int) bool {
	return voters > 0 && voters <= maxRaftMembers && learners <= maxRaftMembers-voters
}

// validRaftMembers 校验规范顺序，避免同一成员配置存在多种日志编码。
func validRaftMembers(voters, learners []uint64) bool {
	if !validRaftMemberCount(len(voters), len(learners)) {
		return false
	}
	for i, id := range voters {
		if id == 0 || i > 0 && voters[i-1] >= id {
			return false
		}
	}
	for i, id := range learners {
		_, voter := slices.BinarySearch(voters, id)
		if id == 0 || i > 0 && learners[i-1] >= id || voter {
			return false
		}
	}
	return true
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
