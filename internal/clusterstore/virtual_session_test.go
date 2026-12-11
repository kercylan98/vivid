package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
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
	position := bytes.Index(image, []byte("VIVIDVS1"))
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
