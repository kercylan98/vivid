package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func applyVirtualSession(t *testing.T, store *Store, session VirtualSession) (VirtualSession, bool) {
	t.Helper()
	command, err := session.Command()
	require.NoError(t, err)
	encoded, err := EncodeCommand(command)
	require.NoError(t, err)
	decoded, err := DecodeCommand(encoded)
	require.NoError(t, err)
	result, err := store.Apply(store.Index()+1, decoded)
	require.NoError(t, err)
	require.NoError(t, result.Err)
	if result.Applied {
		session.Revision = result.Revision
	}
	return session, result.Applied
}

func TestVirtualSession_RenewFenceAndSnapshot(t *testing.T) {
	owner, err := NewVirtualOwner("node.example:9001")
	require.NoError(t, err)
	var store Store
	initial := VirtualSession{Owner: owner, FailureTimeout: time.Second}
	first, applied := applyVirtualSession(t, &store, initial)
	require.True(t, applied)
	_, applied = applyVirtualSession(t, &store, initial)
	require.False(t, applied, "迟到首次创建不能覆盖已存在会话")
	renewed, applied := applyVirtualSession(t, &store, first)
	require.True(t, applied)
	first.Fenced = true
	_, applied = applyVirtualSession(t, &store, first)
	require.False(t, applied, "旧观察不能封禁已续约会话")
	renewed.Fenced = true
	fenced, applied := applyVirtualSession(t, &store, renewed)
	require.True(t, applied)
	_, applied = applyVirtualSession(t, &store, renewed)
	require.False(t, applied)
	fenced.Fenced = false
	_, applied = applyVirtualSession(t, &store, fenced)
	require.False(t, applied, "即使比较最新墓碑版本也不能恢复")
	for _, operation := range []Operation{Put, Delete} {
		_, err := EncodeCommand(Command{Operation: operation, Key: VirtualSessionKey(owner.InstanceID), ExpectedRevision: fenced.Revision})
		require.ErrorIs(t, err, ErrInvalidCommand, "普通写入不能绕过封禁约束")
	}
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	record, exists := restored.Get(VirtualSessionKey(owner.InstanceID))
	value, exists, err := ReadVirtualSession(owner, RaftRuntimeRecord{Record: record, Exists: exists, Term: 1, Index: store.Index()})
	require.NoError(t, err)
	require.True(t, exists)
	require.True(t, value.Fenced)
	require.Equal(t, fenced.Revision, value.Revision)
	_, applied = applyVirtualSession(t, restored, initial)
	require.False(t, applied, "快照恢复不能让旧启动身份重开会话")
	checkFencedVirtualClaims(t, restored, owner)
	restarted, err := NewVirtualOwner(owner.Address)
	require.NoError(t, err)
	initial.Owner = restarted
	_, applied = applyVirtualSession(t, restored, initial)
	require.True(t, applied, "同地址新启动使用独立身份")
}

func TestVirtualSession_InvalidCodecAndRead(t *testing.T) {
	owner, err := NewVirtualOwner("node.example:9001")
	require.NoError(t, err)
	session := VirtualSession{Owner: owner, FailureTimeout: time.Second}
	command, err := session.Command()
	require.NoError(t, err)
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	for size := 1; size < len(data); size++ {
		_, err = DecodeCommand(data[:size])
		require.Error(t, err)
	}
	for _, mutate := range []func(*Command){
		func(c *Command) { c.Key += "0" },
		func(c *Command) { c.Value[16] = 2 },
		func(c *Command) { c.Value[0] ^= 1 },
		func(c *Command) { clear(c.Value[8:16]) },
		func(c *Command) { binary.LittleEndian.PutUint64(c.Value[8:16], ^uint64(0)) },
		func(c *Command) { c.Value[16] = 1 },
	} {
		copy := command
		copy.Value = bytes.Clone(command.Value)
		mutate(&copy)
		_, err := EncodeCommand(copy)
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	store := &Store{}
	opened, applied := applyVirtualSession(t, store, session)
	require.True(t, applied)
	for _, mutate := range []func(*VirtualSession){
		func(s *VirtualSession) { s.Owner.Address = "changed.example:9001" },
		func(s *VirtualSession) { s.FailureTimeout *= 2 },
	} {
		copy := opened
		mutate(&copy)
		_, applied = applyVirtualSession(t, store, copy)
		require.False(t, applied)
	}
	record, exists := store.Get(command.Key)
	for _, invalid := range []RaftRuntimeRecord{
		{Record: record, Exists: exists, Term: 0, Index: store.Index()},
		{Record: Record{Value: record.Value, Revision: store.Index() + 1}, Exists: true, Term: 1, Index: store.Index()},
		{Record: record, Exists: false, Term: 1, Index: store.Index()},
	} {
		_, _, err := ReadVirtualSession(owner, invalid)
		require.ErrorIs(t, err, ErrInvalidVirtualSession)
	}
	image := store.Snapshot()
	// 校验和正确但会话状态不合法的快照同样拒绝，不依赖传输损坏检测。
	position := bytes.Index(image, []byte("VIVIDVS2"))
	require.Positive(t, position)
	image[position+16] = 2
	digest := sha256.Sum256(image[len(snapshotHeader)+sha256.Size:])
	copy(image[len(snapshotHeader):], digest[:])
	_, err = Restore(image)
	require.ErrorIs(t, err, ErrInvalidSnapshot)
}

func TestVirtualSession_WALReplayKeepsFence(t *testing.T) {
	owner, err := NewVirtualOwner("node.example:9001")
	require.NoError(t, err)
	journal, path := createJournal(t)
	var store Store
	session := VirtualSession{Owner: owner, FailureTimeout: time.Second}
	for i := range 3 {
		if i == 2 {
			session.Fenced = true
		}
		command, err := session.Command()
		require.NoError(t, err)
		data, err := EncodeCommand(command)
		require.NoError(t, err)
		index, err := journal.Append(data)
		require.NoError(t, err)
		result, err := store.Apply(index, command)
		require.NoError(t, err)
		require.True(t, result.Applied)
		session.Revision = result.Revision
	}
	require.NoError(t, journal.Close())
	var replay Store
	recovered, err := OpenJournal(path, func(index uint64, data []byte) error {
		command, err := DecodeCommand(data)
		if err != nil {
			return err
		}
		_, err = replay.Apply(index, command)
		return err
	})
	require.NoError(t, err)
	require.NoError(t, recovered.Close())
	require.Equal(t, store.Snapshot(), replay.Snapshot())
	session.Fenced = false
	_, applied := applyVirtualSession(t, &replay, session)
	require.False(t, applied)
	checkFencedVirtualClaims(t, &replay, owner)
}

func checkFencedVirtualClaims(t *testing.T, store *Store, old VirtualOwner) {
	t.Helper()
	claim, err := ClaimVirtualOwnership("counter", "one", old, 0)
	require.NoError(t, err)
	_, err = applyVirtualOwnership(t, store, claim)
	require.ErrorIs(t, err, ErrVirtualOwnershipConflict, "迟到认领不能在释放后重新占用归属")
	next, err := NewVirtualOwner(old.Address)
	require.NoError(t, err)
	_, opened := applyVirtualSession(t, store, VirtualSession{Owner: next, FailureTimeout: time.Second})
	require.True(t, opened)
	claim, err = ClaimVirtualOwnership("counter", "one", next, 0)
	require.NoError(t, err)
	current, err := applyVirtualOwnership(t, store, claim)
	require.NoError(t, err)
	transfer, err := ClaimVirtualOwnership("counter", "one", old, current.Generation)
	require.NoError(t, err)
	_, err = applyVirtualOwnership(t, store, transfer)
	require.ErrorIs(t, err, ErrVirtualOwnershipConflict, "即使代次匹配也不能交给已封禁的会话")
	unchanged, exists := readVirtualOwnership(t, store, current.Kind, current.Name)
	require.True(t, exists)
	require.Equal(t, current, unchanged)
}

func TestVirtualSession_ReclaimAfterSnapshot(t *testing.T) {
	store := new(Store)
	open := func() VirtualSession {
		owner, err := NewVirtualOwner("host.example:9000")
		require.NoError(t, err)
		session, ok := applyVirtualSession(t, store, VirtualSession{Owner: owner, FailureTimeout: time.Second, OpenedAt: store.Index()})
		require.True(t, ok)
		return session
	}
	fence := func(session VirtualSession) {
		session.Fenced = true
		_, ok := applyVirtualSession(t, store, session)
		require.True(t, ok)
	}
	old, live := open(), open()
	claim, err := ClaimVirtualOwnership("counter", "old", old.Owner, 0)
	require.NoError(t, err)
	_, err = applyVirtualOwnership(t, store, claim)
	require.NoError(t, err)
	move, err := ClaimVirtualOwnership("counter", "moved", old.Owner, 0)
	require.NoError(t, err)
	owned, err := applyVirtualOwnership(t, store, move)
	require.NoError(t, err)
	fence(old)
	move, err = ClaimVirtualOwnership("counter", "moved", live.Owner, owned.Generation)
	require.NoError(t, err)
	current, err := applyVirtualOwnership(t, store, move)
	require.NoError(t, err)
	for range virtualFenceLimit - 1 {
		fence(open())
	}
	store, err = Restore(store.Snapshot())
	require.NoError(t, err)
	fence(open())
	require.Len(t, store.fences, virtualFenceLimit)
	_, ok := store.Get(VirtualSessionKey(old.Owner.InstanceID))
	require.False(t, ok)
	_, ok = store.Get(claim.key)
	require.False(t, ok)
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, store.bytes, restored.bytes)
	for _, replica := range []*Store{store, restored} {
		_, ok = applyVirtualSession(t, replica, old)
		require.False(t, ok, "迟到续约不能重开会话")
		original := old
		original.Revision = 0
		_, ok = applyVirtualSession(t, replica, original)
		require.False(t, ok, "回收后不能重放首次创建")
		_, err = applyVirtualOwnership(t, replica, claim)
		require.ErrorIs(t, err, ErrVirtualOwnershipConflict)
		_, ok = applyVirtualSession(t, replica, live)
		require.True(t, ok, "回收边界不影响仍然存活的旧会话")
		got, ok := readVirtualOwnership(t, replica, current.Kind, current.Name)
		require.True(t, ok)
		require.Equal(t, current, got)
	}
	require.Equal(t, store.Snapshot(), restored.Snapshot())
}

func TestVirtualSession_FenceAtCapacity(t *testing.T) {
	for _, capacity := range []string{"bytes", "entries"} {
		t.Run(capacity, func(t *testing.T) {
			var store Store
			owner, err := NewVirtualOwner("host.example:9000")
			require.NoError(t, err)
			session, ok := applyVirtualSession(t, &store, VirtualSession{Owner: owner, FailureTimeout: time.Second})
			require.True(t, ok)
			if capacity == "entries" {
				for i := range maxEntries - 1 {
					require.True(t, apply(t, &store, Command{Operation: Put, Key: strconv.Itoa(i)}).Applied)
				}
			} else {
				value := make([]byte, maxValueBytes)
				for i := 0; store.bytes < maxStateBytes; i++ {
					key := strconv.Itoa(i)
					size := min(len(value), maxStateBytes-store.bytes-len(key))
					require.True(t, apply(t, &store, Command{Operation: Put, Key: key, Value: value[:size]}).Applied)
				}
			}
			require.ErrorIs(t, apply(t, &store, Command{Operation: Put, Key: "overflow", Value: []byte{1}}).Err, ErrCapacity)
			session.Fenced = true
			_, ok = applyVirtualSession(t, &store, session)
			require.True(t, ok, "容量已满仍必须允许封禁已有会话")
			restored, err := Restore(store.Snapshot())
			require.NoError(t, err)
			require.Equal(t, store.Snapshot(), restored.Snapshot())
		})
	}
}

func TestVirtualSession_ReclaimWALReplayAndStaleOpen(t *testing.T) {
	journal, path := createJournal(t)
	var store Store
	appendSession := func(session VirtualSession) (VirtualSession, bool) {
		command, err := session.Command()
		require.NoError(t, err)
		data, err := EncodeCommand(command)
		require.NoError(t, err)
		index, err := journal.Append(data)
		require.NoError(t, err)
		result, err := store.Apply(index, command)
		require.NoError(t, err)
		require.NoError(t, result.Err)
		if result.Applied {
			session.Revision = result.Revision
		}
		return session, result.Applied
	}
	var old VirtualSession
	for i := range virtualFenceLimit + 1 {
		owner, err := NewVirtualOwner("host.example:9000")
		require.NoError(t, err)
		session := VirtualSession{Owner: owner, FailureTimeout: time.Second, OpenedAt: store.Index()}
		if i == 0 {
			old = session
		}
		session, ok := appendSession(session)
		require.True(t, ok)
		session.Fenced = true
		_, ok = appendSession(session)
		require.True(t, ok)
	}
	_, ok := appendSession(old)
	require.False(t, ok, "已回收身份的迟到首次创建仍被水位拒绝")
	owner, err := NewVirtualOwner("host.example:9000")
	require.NoError(t, err)
	_, ok = appendSession(VirtualSession{Owner: owner, FailureTimeout: time.Second, OpenedAt: old.OpenedAt})
	require.False(t, ok, "读取位置过期的新身份也不能绕过回收边界")
	_, ok = appendSession(VirtualSession{Owner: owner, FailureTimeout: time.Second, OpenedAt: store.Index()})
	require.True(t, ok)
	require.NoError(t, journal.Close())
	var replay Store
	recovered, err := OpenJournal(path, func(index uint64, data []byte) error {
		command, err := DecodeCommand(data)
		if err != nil {
			return err
		}
		_, err = replay.Apply(index, command)
		return err
	})
	require.NoError(t, err)
	require.NoError(t, recovered.Close())
	require.Equal(t, store.Snapshot(), replay.Snapshot())
	image := store.Snapshot()
	restored, err := Restore(image)
	require.NoError(t, err)
	clear(image)
	require.Equal(t, store.Snapshot(), restored.Snapshot(), "恢复状态与快照输入不共享数据")
	_, ok = applyVirtualSession(t, restored, old)
	require.False(t, ok)
}

func FuzzVirtualSession_Decode(f *testing.F) {
	owner := VirtualOwner{InstanceID: [16]byte{1}, Address: "node.example:9001"}
	command, _ := (VirtualSession{Owner: owner, FailureTimeout: time.Second}).Command()
	f.Add(command.Value)
	f.Fuzz(func(t *testing.T, value []byte) {
		session, err := decodeVirtualSession(value)
		if err == nil {
			if session.Fenced {
				session.Revision = 1
			}
			command, err := session.Command()
			require.NoError(t, err)
			require.Equal(t, value, command.Value)
		}
	})
}
