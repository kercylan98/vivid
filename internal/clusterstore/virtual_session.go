package clusterstore

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"time"
)

const virtualSessionPrefix = "virtual-session:"

var ErrInvalidVirtualSession = errors.New("invalid virtual owner session")

// VirtualSession 绑定一次节点启动。Revision 每次成功续约变化，Fenced 只前进不回退。
// FailureTimeout 是观察方的本地连续观察窗口，不是时钟租约或进程死亡证明。
type VirtualSession struct {
	Owner          VirtualOwner
	FailureTimeout time.Duration
	Revision       uint64
	Fenced         bool
}

func VirtualSessionKey(instance [16]byte) string {
	return virtualSessionPrefix + hex.EncodeToString(instance[:])
}

// Command 的比较与状态转换在同一已提交位置应用；未知写入须先读取，不推测新 Revision。
func (s VirtualSession) Command() (Command, error) {
	if !validVirtualOwner(s.Owner) || s.FailureTimeout <= 0 || s.Fenced && s.Revision == 0 {
		return Command{}, ErrInvalidVirtualSession
	}
	value := make([]byte, 17, 17+virtualOwnerHeader+len(s.Owner.Address))
	copy(value, "VIVIDVS1")
	binary.LittleEndian.PutUint64(value[8:], uint64(s.FailureTimeout))
	if s.Fenced {
		value[16] = 1
	}
	value = append(value, encodeVirtualOwner(s.Owner)...)
	return Command{Operation: UpdateVirtualSession, Key: VirtualSessionKey(s.Owner.InstanceID), ExpectedRevision: s.Revision, Value: value}, nil
}

func decodeVirtualSession(value []byte) (VirtualSession, error) {
	if len(value) < 17+virtualOwnerHeader || len(value) > 17+virtualOwnerHeader+maxVirtualAddressBytes || string(value[:8]) != "VIVIDVS1" || value[16] > 1 {
		return VirtualSession{}, ErrInvalidVirtualSession
	}
	owner, err := decodeVirtualOwner(value[17:])
	s := VirtualSession{Owner: owner, FailureTimeout: time.Duration(binary.LittleEndian.Uint64(value[8:])), Fenced: value[16] == 1}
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
		return VirtualSession{}, false, nil
	}
	session, err := decodeVirtualSession(record.Value)
	if err != nil || session.Owner != owner || record.Revision == 0 || record.Revision > record.Index {
		return VirtualSession{}, false, ErrInvalidVirtualSession
	}
	session.Revision = record.Revision
	return session, true, nil
}

func validVirtualSessionTransition(current Record, exists bool, value []byte) bool {
	next, err := decodeVirtualSession(value)
	if err != nil {
		return false
	}
	if !exists {
		return !next.Fenced
	}
	previous, err := decodeVirtualSession(current.Value)
	return err == nil && !previous.Fenced && previous.Owner == next.Owner && previous.FailureTimeout == next.FailureTimeout
}
