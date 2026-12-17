package clusterstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"

	"github.com/kercylan98/vivid/internal/utils"
)

const (
	memberRegistrationKey      = "coordination:members"
	memberRegistrationMagic    = "VIVIDMR2"
	memberRegistrationHeader   = 10
	maxMemberAddressBytes      = 512
	maxMemberDataCenterBytes   = 128
	maxMemberRegistrationBytes = memberRegistrationHeader + maxRaftMembers*(12+maxMemberAddressBytes+maxMemberDataCenterBytes)
)

var ErrMemberRegistrationConflict = errors.New("coordination member registration conflicts with existing identities")

// RegisteredMember 保存稳定编号、联络地址与地域，不包含角色，也不授予通信或投票资格。
// 当前登记只允许追加；移除投票成员不能释放编号、地址或地域供另一节点复用。
type RegisteredMember struct {
	ID         uint64
	Address    string
	DataCenter string
}

// RegisterMembersCommand 准备完整登记表，按编号规范排序并复制，不修改输入。
// expectedRevision 比较登记表版本，0 要求尚未建立；原登记须全部保留且地址、地域不变。
// 命令仍须由 Leader 提交并应用；不修改启动声明、路由或 Raft 成员配置。
func RegisterMembersCommand(expectedRevision uint64, members []RegisteredMember) (Command, error) {
	if len(members) == 0 || len(members) > maxRaftMembers {
		return Command{}, ErrInvalidCommand
	}
	members = slices.Clone(members)
	slices.SortFunc(members, func(a, b RegisteredMember) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	size := memberRegistrationHeader
	addresses := make(map[string]bool, len(members))
	for i, member := range members {
		if member.ID == 0 || i > 0 && members[i-1].ID == member.ID || !validMemberAddress(member.Address) || !validMemberDataCenter(member.DataCenter) || addresses[member.Address] {
			return Command{}, ErrInvalidCommand
		}
		addresses[member.Address] = true
		size += 12 + len(member.Address) + len(member.DataCenter)
	}
	data := make([]byte, 0, size)
	data = append(data, memberRegistrationMagic...)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(members)))
	for _, member := range members {
		data = binary.LittleEndian.AppendUint64(data, member.ID)
		data = binary.LittleEndian.AppendUint16(data, uint16(len(member.Address)))
		data = binary.LittleEndian.AppendUint16(data, uint16(len(member.DataCenter)))
		data = append(data, member.Address...)
		data = append(data, member.DataCenter...)
	}
	return Command{Operation: RegisterMembers, Key: memberRegistrationKey, Value: data, ExpectedRevision: expectedRevision}, nil
}

// RegisteredMembers 返回本地已应用的登记副本及版本，不能用作线性一致读或接纳新节点的证明。
func (s *Store) RegisteredMembers() ([]RegisteredMember, uint64, error) {
	record, exists := s.records[memberRegistrationKey]
	if !exists {
		return nil, 0, nil
	}
	members, err := decodeRegisteredMembers(record.Value)
	return members, record.Revision, err
}

func validMemberAddress(address string) bool {
	if len(address) == 0 || len(address) > maxMemberAddressBytes {
		return false
	}
	normalized, ok := utils.NormalizeRemoteAddress(address)
	return ok && normalized == address
}

func validMemberDataCenter(value string) bool {
	return value == "" || utils.IsValidClusterLabel(value)
}

// decodeRegisteredMembers 先校验总量与每条长度，地址和返回切片均不借用输入。
func decodeRegisteredMembers(data []byte) ([]RegisteredMember, error) {
	if !validMemberRegistration(data) {
		return nil, ErrInvalidCommand
	}
	count := int(binary.LittleEndian.Uint16(data[8:]))
	members := make([]RegisteredMember, count)
	position := memberRegistrationHeader
	for i := range members {
		id := binary.LittleEndian.Uint64(data[position:])
		size := int(binary.LittleEndian.Uint16(data[position+8:]))
		dcBytes := int(binary.LittleEndian.Uint16(data[position+10:]))
		position += 12
		members[i] = RegisteredMember{ID: id, Address: string(data[position : position+size]), DataCenter: string(data[position+size : position+size+dcBytes])}
		position += size + dcBytes
	}
	return members, nil
}

// validMemberRegistration 不构造成员切片；重复地址按至多 256 项的登记表检查。
// 地址只按声明文本比较，不解析 DNS，也不把不同别名当成同一物理节点。
func validMemberRegistration(data []byte) bool {
	if len(data) < memberRegistrationHeader || len(data) > maxMemberRegistrationBytes || string(data[:8]) != memberRegistrationMagic {
		return false
	}
	count := int(binary.LittleEndian.Uint16(data[8:]))
	if count == 0 || count > maxRaftMembers || count*13 > len(data)-memberRegistrationHeader {
		return false
	}
	var previous uint64
	position := memberRegistrationHeader
	addresses := make(map[string]bool, count)
	for range count {
		if len(data)-position < 12 {
			return false
		}
		id := binary.LittleEndian.Uint64(data[position:])
		size := int(binary.LittleEndian.Uint16(data[position+8:]))
		dcBytes := int(binary.LittleEndian.Uint16(data[position+10:]))
		position += 12
		if id <= previous || size == 0 || size > maxMemberAddressBytes || dcBytes > maxMemberDataCenterBytes || size+dcBytes > len(data)-position {
			return false
		}
		address := string(data[position : position+size])
		if !validMemberAddress(address) || !validMemberDataCenter(string(data[position+size:position+size+dcBytes])) || addresses[address] {
			return false
		}
		addresses[address] = true
		previous, position = id, position+size+dcBytes
	}
	return position == len(data)
}

// extendsMemberRegistration 只比较已经校验的规范表，旧编号、地址与地域不可删除或替换。
func extendsMemberRegistration(previous, next []byte) bool {
	oldPosition, newPosition := memberRegistrationHeader, memberRegistrationHeader
	for oldPosition < len(previous) && newPosition < len(next) {
		oldID, newID := binary.LittleEndian.Uint64(previous[oldPosition:]), binary.LittleEndian.Uint64(next[newPosition:])
		oldSize, newSize := int(binary.LittleEndian.Uint16(previous[oldPosition+8:]))+int(binary.LittleEndian.Uint16(previous[oldPosition+10:])), int(binary.LittleEndian.Uint16(next[newPosition+8:]))+int(binary.LittleEndian.Uint16(next[newPosition+10:]))
		if newID > oldID {
			return false
		}
		if newID == oldID {
			if !bytes.Equal(previous[oldPosition+8:oldPosition+12+oldSize], next[newPosition+8:newPosition+12+newSize]) {
				return false
			}
			oldPosition += 12 + oldSize
		}
		newPosition += 12 + newSize
	}
	return oldPosition == len(previous)
}
