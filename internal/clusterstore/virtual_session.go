package clusterstore

import (
	"cmp"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"time"
)

const virtualSessionPrefix = "virtual-session:"

// 只保留最近一批封禁记录，最早保留的封禁位置同时隔离已回收会话的创建请求。
const virtualFenceLimit = 256

var ErrInvalidVirtualSession = errors.New("invalid virtual owner session")

// VirtualSession 绑定一次节点启动。Revision 每次成功续约变化，Fenced 只前进不回退。
// FailureTimeout 是观察方的本地连续观察窗口，不是时钟租约或进程死亡证明。
type VirtualSession struct {
	Owner          VirtualOwner
	FailureTimeout time.Duration
	OpenedAt       uint64 // 首次确定会话不存在的一致性读取位置，重试不得刷新
	Revision       uint64
	Fenced         bool
}

func VirtualSessionKey(instance [16]byte) string {
	return virtualSessionPrefix + hex.EncodeToString(instance[:])
}

// acceptVirtualOwner 同时拒绝已封禁和已回收的会话，迟到认领不能重建空闲归属。
func (s *Store) acceptVirtualOwner(value []byte) bool {
	owner, err := decodeVirtualOwner(value)
	if err != nil {
		return false
	}
	record := s.records[VirtualSessionKey(owner.InstanceID)]
	session, err := decodeVirtualSession(record.Value)
	return err == nil && !session.Fenced && session.Owner == owner
}

// Command 的比较与状态转换在同一已提交位置应用；未知写入须先读取，不推测新 Revision。
func (s VirtualSession) Command() (Command, error) {
	if !validVirtualOwner(s.Owner) || s.FailureTimeout <= 0 || s.Fenced && s.Revision == 0 {
		return Command{}, ErrInvalidVirtualSession
	}
	value := make([]byte, 25, 25+virtualOwnerHeader+len(s.Owner.Address))
	copy(value, "VIVIDVS2")
	binary.LittleEndian.PutUint64(value[8:], uint64(s.FailureTimeout))
	if s.Fenced {
		value[16] = 1
	}
	binary.LittleEndian.PutUint64(value[17:], s.OpenedAt)
	value = append(value, encodeVirtualOwner(s.Owner)...)
	return Command{Operation: UpdateVirtualSession, Key: VirtualSessionKey(s.Owner.InstanceID), ExpectedRevision: s.Revision, Value: value}, nil
}

func decodeVirtualSession(value []byte) (VirtualSession, error) {
	if len(value) < 25+virtualOwnerHeader || len(value) > 25+virtualOwnerHeader+maxVirtualAddressBytes || string(value[:8]) != "VIVIDVS2" || value[16] > 1 {
		return VirtualSession{}, ErrInvalidVirtualSession
	}
	owner, err := decodeVirtualOwner(value[25:])
	s := VirtualSession{Owner: owner, FailureTimeout: time.Duration(binary.LittleEndian.Uint64(value[8:])), Fenced: value[16] == 1}
	s.OpenedAt = binary.LittleEndian.Uint64(value[17:])
	if err != nil || s.FailureTimeout <= 0 {
		return VirtualSession{}, ErrInvalidVirtualSession
	}
	return s, nil
}

// ReadVirtualSession 只消费对应启动身份的一致性读取，不接受本地诊断数据。
func ReadVirtualSession(owner VirtualOwner, record RaftRuntimeRecord) (VirtualSession, bool, error) {
	if record.Err != nil {
		return VirtualSession{}, false, record.Err
	}
	if !validVirtualOwner(owner) || record.Term == 0 || record.Index == 0 {
		return VirtualSession{}, false, ErrInvalidVirtualSession
	}
	if !record.Exists {
		if record.Revision != 0 || len(record.Value) != 0 {
			return VirtualSession{}, false, ErrInvalidVirtualSession
		}
		return VirtualSession{Owner: owner, OpenedAt: record.Index}, false, nil
	}
	session, err := decodeVirtualSession(record.Value)
	if err != nil || session.Owner != owner || session.OpenedAt >= record.Revision || record.Revision > record.Index {
		return VirtualSession{}, false, ErrInvalidVirtualSession
	}
	session.Revision = record.Revision
	return session, true, nil
}

func (s *Store) validVirtualSessionTransition(current Record, exists bool, value []byte) bool {
	next, err := decodeVirtualSession(value)
	if err != nil {
		return false
	}
	if !exists {
		return !next.Fenced && next.OpenedAt < s.index && (len(s.fences) < virtualFenceLimit || next.OpenedAt >= s.records[s.fences[0]].Revision)
	}
	previous, err := decodeVirtualSession(current.Value)
	return err == nil && !previous.Fenced && previous.Owner == next.Owner && previous.OpenedAt == next.OpenedAt && previous.FailureTimeout == next.FailureTimeout
}

// indexOwnership 仅索引当前代次。转移后回收旧会话不能误删新所有者的记录。
func (s *Store) indexOwnership(key string, previous, next []byte) {
	if previous != nil {
		owner, _ := decodeVirtualOwner(previous)
		keys := s.owned[owner.InstanceID]
		delete(keys, key)
		if len(keys) == 0 {
			delete(s.owned, owner.InstanceID)
		}
	}
	if next == nil {
		return
	}
	if s.owned == nil {
		s.owned = make(map[[16]byte]map[string]struct{})
	}
	owner, _ := decodeVirtualOwner(next)
	keys := s.owned[owner.InstanceID]
	if keys == nil {
		keys = make(map[string]struct{})
		s.owned[owner.InstanceID] = keys
	}
	keys[key] = struct{}{}
}

func (s *Store) recordFence(key string) {
	if len(s.fences) == virtualFenceLimit {
		old := s.fences[0]
		session, _ := decodeVirtualSession(s.records[old].Value)
		for name := range s.owned[session.Owner.InstanceID] {
			s.removeRecord(name)
		}
		delete(s.owned, session.Owner.InstanceID)
		s.removeRecord(old)
		s.fences = s.fences[1:]
	}
	s.fences = append(s.fences, key)
}

// restoreSessions 从持久化的封禁位置重建顺序，快照中的键顺序不参与淘汰。
func (s *Store) restoreSessions() error {
	if len(s.fences) > virtualFenceLimit {
		return ErrInvalidSnapshot
	}
	slices.SortFunc(s.fences, func(a, b string) int {
		return cmp.Compare(s.records[a].Revision, s.records[b].Revision)
	})
	for i := 1; i < len(s.fences); i++ {
		if s.records[s.fences[i-1]].Revision == s.records[s.fences[i]].Revision {
			return ErrInvalidSnapshot
		}
	}
	for id, keys := range s.owned {
		session, err := decodeVirtualSession(s.records[VirtualSessionKey(id)].Value)
		if err != nil {
			return ErrInvalidSnapshot
		}
		for key := range keys {
			owner, err := decodeVirtualOwner(s.records[key].Value)
			if err != nil || session.Owner != owner {
				return ErrInvalidSnapshot
			}
		}
	}
	return nil
}
