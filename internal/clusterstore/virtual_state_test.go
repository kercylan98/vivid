package clusterstore

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVirtualState_OwnershipSessionAndRevision(t *testing.T) {
	store := new(Store)
	apply := func(command Command) Result {
		t.Helper()
		encoded, err := EncodeCommand(command)
		require.NoError(t, err)
		decoded, err := DecodeCommand(encoded)
		require.NoError(t, err)
		result, err := store.Apply(store.Index()+1, decoded)
		require.NoError(t, err)
		return result
	}
	owner, err := NewVirtualOwner("node.example:9001")
	require.NoError(t, err)
	change, err := ClaimVirtualOwnership("a/b", "c%", owner, 0)
	require.NoError(t, err)
	o := change.ownership
	require.False(t, apply(change.Request(0).Command).Applied, "没有打开会话不能取得归属")
	session, ok := applyVirtualSession(t, store, VirtualSession{Owner: owner, FailureTimeout: time.Second})
	require.True(t, ok)
	o.Generation = apply(change.Request(0).Command).Revision
	data := bytes.Repeat([]byte{3}, DefaultVirtualStateBytes)
	command, err := VirtualStateCommand(o, 0, data)
	require.NoError(t, err)
	data[0] = 4
	first := apply(command)
	require.True(t, first.Applied)
	require.False(t, apply(command).Applied, "不能覆盖更高版本")
	command.ExpectedRevision = first.Revision
	session, ok = applyVirtualSession(t, store, session)
	require.True(t, ok)
	second := apply(command)
	require.True(t, second.Applied, "续约不改变身份")
	command.ExpectedRevision = second.Revision
	store, err = Restore(store.Snapshot())
	require.NoError(t, err)
	record, exists := store.Get(command.Key)
	value, revision, err := ReadVirtualState(command.Key, RaftRuntimeRecord{Record: record, Term: 1, Index: store.Index(), Exists: exists})
	require.NoError(t, err)
	require.Equal(t, second.Revision, revision)
	require.Len(t, value, DefaultVirtualStateBytes)
	require.Equal(t, byte(3), value[0])
	wrong := command
	wrong.Value = bytes.Clone(command.Value)
	wrong.Value[8] ^= 1
	require.False(t, apply(wrong).Applied)
	release, err := o.Release()
	require.NoError(t, err)
	require.True(t, apply(release.Request(0).Command).Applied)
	require.False(t, apply(command).Applied)
	o.Generation = apply(change.Request(0).Command).Revision
	require.False(t, apply(command).Applied, "原节点重新取得归属也不能沿用旧句柄")
	next, err := VirtualStateCommand(o, revision, nil)
	require.NoError(t, err)
	require.True(t, apply(next).Applied)
	session.Fenced = true
	_, ok = applyVirtualSession(t, store, session)
	require.True(t, ok)
	record, _ = store.Get(next.Key)
	next.ExpectedRevision = record.Revision
	require.False(t, apply(next).Applied, "封禁在接管前即阻止写入")
	store, err = Restore(store.Snapshot())
	require.NoError(t, err)
	require.False(t, apply(next).Applied)
}

func TestVirtualState_ValidationAndCapacity(t *testing.T) {
	owner, err := NewVirtualOwner("node.example:9001")
	require.NoError(t, err)
	o := VirtualOwnership{Kind: "a", Name: "b/c", Owner: owner, Generation: 2}
	_, err = VirtualStateCommand(o, 0, make([]byte, maxVirtualStateBytes+1))
	require.ErrorIs(t, err, ErrInvalidVirtualState)
	command, err := VirtualStateCommand(o, 0, nil)
	require.NoError(t, err)
	for _, bad := range []Command{
		{Operation: Put, Key: command.Key, Value: command.Value},
		{Operation: Delete, Key: command.Key},
		{Operation: SaveVirtualState, Key: "vstate:a/b/c", Value: command.Value},
		{Operation: SaveVirtualState, Key: command.Key, Value: command.Value[:virtualStateHeader-1]},
		{Operation: SaveVirtualState, Key: command.Key, Value: make([]byte, virtualStateHeader)},
	} {
		_, err = EncodeCommand(bad)
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	store := new(Store)
	_, ok := applyVirtualSession(t, store, VirtualSession{Owner: owner, FailureTimeout: time.Second})
	require.True(t, ok)
	claim, err := ClaimVirtualOwnership(o.Kind, o.Name, owner, 0)
	require.NoError(t, err)
	_, err = store.Apply(2, claim.Request(0).Command)
	require.NoError(t, err)
	used := store.bytes
	store.bytes = maxStateBytes
	result, err := store.Apply(3, command)
	require.NoError(t, err)
	require.ErrorIs(t, result.Err, ErrCapacity)
	_, exists := store.Get(command.Key)
	require.False(t, exists)
	store.bytes = used
	result, err = store.Apply(4, command)
	require.NoError(t, err)
	require.True(t, result.Applied)
	binary.LittleEndian.PutUint64(store.records[command.Key].Value, result.Revision)
	_, err = Restore(store.Snapshot())
	require.ErrorIs(t, err, ErrInvalidSnapshot)
}
