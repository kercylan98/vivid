package clusterstore

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
)

const (
	raftConfigurationChangeMagic = "VIVIDCF1"
	raftConfigurationChangeBytes = 8 + sha256.Size*2 + 8 + 2*2
)

var (
	ErrInvalidRaftConfigurationChange = errors.New("invalid raft configuration change")
	ErrRaftConfigurationConflict      = errors.New("raft configuration precondition does not match")
)

// raftConfigurationChange 只描述稳定组内的目标配置，Previous 绑定预期旧版本及成员角色。
// 编解码与前置校验不追加日志、不更改投票权，也不证明 Learner 已追平或取得变更多数派。
type raftConfigurationChange struct {
	Group, Previous [sha256.Size]byte
	Version         uint64
	Voters          []uint64
	Learners        []uint64
}

// encodeRaftConfigurationChange 返回独立且有界的记录，目标列表顺序不影响编码。
// 记录不保存 NodeID、地址或业务命令；目标可以移除当前节点，实际失权须由共识协议处理。
func encodeRaftConfigurationChange(current RaftConfig, voters, learners []uint64) ([]byte, error) {
	current, err := normalizeRaftConfig(current)
	if err != nil {
		return nil, err
	}
	if current.Version == ^uint64(0) {
		return nil, ErrRaftExhausted
	}
	voters, learners, err = normalizeRaftMembers(voters, learners)
	if err != nil || slices.Equal(current.Voters, voters) && slices.Equal(current.Learners, learners) {
		return nil, ErrInvalidRaftConfigurationChange
	}
	return (raftConfigurationChange{Group: raftGroupIdentity(current), Previous: raftConfigurationIdentity(current), Version: current.Version + 1, Voters: voters, Learners: learners}).encode(), nil
}

// runtimeConfigurationChange 的当前角色已由持久化序列校验，地址锚点仍使用原始声明。
// 仅规范化角色生成CF1，不要求新增成员出现在初始地址表或本地仍属于当前配置。
func runtimeConfigurationChange(current RaftConfig, voters, learners []uint64) ([]byte, error) {
	current.Registration, current.Bootstrap = nil, nil
	if len(current.Voters) == 0 {
		return nil, ErrInvalidRaftConfig
	}
	current.NodeID = current.Voters[0]
	return encodeRaftConfigurationChange(current, voters, learners)
}

// encode 只编码已校验的规范记录，供变更日志与检查点共同使用。
func (c raftConfigurationChange) encode() []byte {
	data := make([]byte, 0, raftConfigurationChangeBytes+(len(c.Voters)+len(c.Learners))*8)
	data = append(data, raftConfigurationChangeMagic...)
	data = append(data, c.Group[:]...)
	data = append(data, c.Previous[:]...)
	data = binary.LittleEndian.AppendUint64(data, c.Version)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(c.Voters)))
	data = binary.LittleEndian.AppendUint16(data, uint16(len(c.Learners)))
	for _, members := range [][]uint64{c.Voters, c.Learners} {
		for _, id := range members {
			data = binary.LittleEndian.AppendUint64(data, id)
		}
	}
	return data
}

// decodeRaftConfigurationChange 在分配成员列表前校验完整长度，不借用输入缓冲。
// 解码只接纳规范顺序；损坏、未知格式和尾随字节不回退为普通业务命令。
func decodeRaftConfigurationChange(data []byte) (raftConfigurationChange, error) {
	if len(data) < raftConfigurationChangeBytes || len(data) > raftConfigurationChangeBytes+maxRaftMembers*8 || string(data[:8]) != raftConfigurationChangeMagic {
		return raftConfigurationChange{}, ErrInvalidRaftConfigurationChange
	}
	voters := int(binary.LittleEndian.Uint16(data[80:]))
	learners := int(binary.LittleEndian.Uint16(data[82:]))
	if !validRaftMemberCount(voters, learners) || len(data) != raftConfigurationChangeBytes+(voters+learners)*8 {
		return raftConfigurationChange{}, ErrInvalidRaftConfigurationChange
	}
	change := raftConfigurationChange{Version: binary.LittleEndian.Uint64(data[72:])}
	copy(change.Group[:], data[8:40])
	copy(change.Previous[:], data[40:72])
	// 两类成员共用一次有界分配，容量截断以免 append 覆盖另一类成员。
	members := make([]uint64, voters+learners)
	for i := range members {
		members[i] = binary.LittleEndian.Uint64(data[raftConfigurationChangeBytes+i*8:])
	}
	change.Voters, change.Learners = members[:voters:voters], members[voters:]
	if !change.valid() {
		return raftConfigurationChange{}, ErrInvalidRaftConfigurationChange
	}
	return change, nil
}

func (c raftConfigurationChange) valid() bool {
	return c.Group != [sha256.Size]byte{} && c.Previous != [sha256.Size]byte{} && c.Version > 1 && validRaftMembers(c.Voters, c.Learners)
}

// check 核对记录的预期旧配置；版本相同但成员或角色不同时也不能复用该记录。
// 通过仅表示内容与前置条件有效，不能代替接纳、持久化、提交及应用各阶段的授权。
func (c raftConfigurationChange) check(current RaftConfig) error {
	if !c.valid() {
		return ErrInvalidRaftConfigurationChange
	}
	current, err := normalizeRaftConfig(current)
	if err != nil {
		return err
	}
	return c.checkConfiguration(current)
}

// checkConfiguration 仅接收内部规范化配置，不以本地节点是否仍在成员中限制日志恢复。
func (c raftConfigurationChange) checkConfiguration(current RaftConfig) error {
	if !c.valid() {
		return ErrInvalidRaftConfigurationChange
	}
	if c.Group != raftGroupIdentity(current) {
		return ErrRaftIdentity
	}
	if current.Version == ^uint64(0) {
		return ErrRaftExhausted
	}
	if c.Version != current.Version+1 || c.Previous != raftConfigurationIdentity(current) {
		return ErrRaftConfigurationConflict
	}
	if slices.Equal(current.Voters, c.Voters) && slices.Equal(current.Learners, c.Learners) {
		return ErrInvalidRaftConfigurationChange
	}
	return nil
}
