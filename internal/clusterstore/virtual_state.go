package clusterstore

import (
	"encoding/binary"
	"errors"
	"net/url"
	"strings"
)

const (
	virtualStatePrefix       = "vstate:"
	virtualStateHeader       = 8 + 16                             // 归属代次和会话身份
	DefaultVirtualStateBytes = 64 << 10                           // 默认业务保护额度，协议硬上限独立
	maxVirtualStateBytes     = maxValueBytes - virtualStateHeader // 协议硬边界，业务保护值由集群策略决定
)

var ErrInvalidVirtualState = errors.New("invalid virtual actor state")

// VirtualStateKey 仅按逻辑身份寻址，重新激活不改变状态键。
func VirtualStateKey(kind, name string) (string, error) {
	key, err := VirtualOwnershipKey(kind, name)
	if err != nil {
		return "", err
	}
	return virtualStatePrefix + key[len(virtualOwnershipPrefix):], nil
}

// VirtualStateCommand 固定发起写入的激活身份；续约不改变会话身份。
func VirtualStateCommand(o VirtualOwnership, expected uint64, data []byte) (Command, error) {
	key, err := VirtualStateKey(o.Kind, o.Name)
	if err != nil || !validVirtualOwner(o.Owner) || o.Generation == 0 || len(data) > maxVirtualStateBytes {
		return Command{}, ErrInvalidVirtualState
	}
	value := make([]byte, virtualStateHeader+len(data))
	binary.LittleEndian.PutUint64(value, o.Generation)
	copy(value[8:], o.Owner.InstanceID[:])
	copy(value[virtualStateHeader:], data)
	return Command{Operation: SaveVirtualState, Key: key, Value: value, ExpectedRevision: expected}, nil
}

func validVirtualState(key string, value []byte) bool {
	if !validKey(key) || !strings.HasPrefix(key, virtualStatePrefix) || len(value) < virtualStateHeader || len(value) > virtualStateHeader+maxVirtualStateBytes {
		return false
	}
	// 全零来源仅表示离线恢复的新组初始数据，不携带旧归属或会话身份。
	if (binary.LittleEndian.Uint64(value) == 0) != ([16]byte(value[8:]) == [16]byte{}) {
		return false
	}
	left, right, ok := strings.Cut(key[len(virtualStatePrefix):], "/")
	if !ok {
		return false
	}
	kind, e1 := url.PathUnescape(left)
	name, e2 := url.PathUnescape(right)
	canonical, err := VirtualStateKey(kind, name)
	return e1 == nil && e2 == nil && err == nil && canonical == key
}

func validVirtualStateCommand(key string, value []byte) bool {
	return validVirtualState(key, value) && binary.LittleEndian.Uint64(value) != 0
}

// acceptVirtualState 与状态版本比较和写入在同一次 Apply 内完成，旧回调不能跨越封禁或归属变更。
func (s *Store) acceptVirtualState(command Command) bool {
	ownership := s.records[virtualOwnershipPrefix+command.Key[len(virtualStatePrefix):]]
	if ownership.Revision != binary.LittleEndian.Uint64(command.Value) {
		return false
	}
	owner, err := decodeVirtualOwner(ownership.Value)
	if err != nil || owner.InstanceID != [16]byte(command.Value[8:]) {
		return false
	}
	session, err := decodeVirtualSession(s.records[VirtualSessionKey(owner.InstanceID)].Value)
	return err == nil && !session.Fenced && session.Owner == owner
}

// ReadVirtualState 返回独立读取结果中的业务部分；旧代次提交的状态允许后续激活恢复。
func ReadVirtualState(key string, record RaftRuntimeRecord) ([]byte, uint64, error) {
	if record.Err != nil {
		return nil, 0, record.Err
	}
	if record.Term == 0 || record.Index == 0 || record.Revision > record.Index {
		return nil, 0, ErrInvalidVirtualState
	}
	if !record.Exists && record.Revision == 0 && len(record.Value) == 0 {
		return nil, 0, nil
	}
	if !record.Exists || !validVirtualState(key, record.Value) || binary.LittleEndian.Uint64(record.Value) >= record.Revision {
		return nil, 0, ErrInvalidVirtualState
	}
	return record.Value[virtualStateHeader:], record.Revision, nil
}
