package clusterstore

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBusinessKey_Isolation(t *testing.T) {
	keys := make(map[string]bool)
	for _, pair := range [][2]string{{"a", "bc"}, {"ab", "c"}, {"a/", "../b"}, {"\x00", memberRegistrationKey}, {"中文", "房间/一"}} {
		key, err := BusinessKey(pair[0], pair[1])
		require.NoError(t, err)
		require.True(t, validBusinessKey(key))
		require.False(t, keys[key])
		keys[key] = true
		var store Store
		_, err = store.Apply(1, Command{Operation: Put, Key: key})
		require.ErrorIs(t, err, ErrInvalidCommand, "普通协调操作不能覆盖业务命名空间")
		_, err = store.Apply(1, Command{Operation: BusinessPut, Key: memberRegistrationKey})
		require.ErrorIs(t, err, ErrInvalidCommand, "业务操作不能覆盖内部记录")
	}
	for _, key := range []string{businessPrefix, businessPrefix + "01:ab", businessPrefix + "129:a", businessPrefix + "1:\xffk", businessPrefix + "1:中文", businessPrefix + "1:a", businessPrefix + "1:a" + strings.Repeat("k", 769)} {
		require.False(t, validBusinessKey(key), "%q", key)
		_, err := Restore(snapshotData(snapshotPayload(1, key)))
		require.ErrorIs(t, err, ErrInvalidSnapshot)
	}
}

func TestBusinessStore_CASAndRecovery(t *testing.T) {
	key, err := BusinessKey("rooms", "one")
	require.NoError(t, err)
	var store Store
	value := []byte("first")
	created := apply(t, &store, Command{Operation: BusinessPut, Key: key, Value: value})
	require.True(t, created.Applied)
	clear(value)
	current, exists := store.Get(key)
	require.True(t, exists)
	require.Equal(t, "first", string(current.Value))
	require.False(t, apply(t, &store, Command{Operation: BusinessPut, Key: key}).Applied)
	updated := apply(t, &store, Command{Operation: BusinessPut, Key: key, ExpectedRevision: created.Revision, Value: []byte("second")})
	require.True(t, updated.Applied)
	require.False(t, apply(t, &store, Command{Operation: BusinessDelete, Key: key, ExpectedRevision: created.Revision}).Applied)
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, store.businessBytes, restored.businessBytes)
	require.Equal(t, store.businessEntries, restored.businessEntries)
	require.True(t, apply(t, restored, Command{Operation: BusinessDelete, Key: key, ExpectedRevision: updated.Revision}).Applied)
	require.Zero(t, restored.businessBytes)
	require.Zero(t, restored.businessEntries)
	next := apply(t, restored, Command{Operation: BusinessPut, Key: key})
	require.Greater(t, next.Revision, updated.Revision)
	require.False(t, apply(t, restored, Command{Operation: BusinessPut, Key: key, ExpectedRevision: updated.Revision}).Applied)
	for _, command := range []Command{{Operation: BusinessPut, Key: key, Value: make([]byte, maxValueBytes+1)}, {Operation: BusinessDelete, Key: key}, {Operation: BusinessDelete, Key: key, ExpectedRevision: 1, Value: []byte{1}}} {
		_, err = EncodeCommand(command)
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	command := Command{Operation: BusinessPut, Key: key, ExpectedRevision: next.Revision, Value: []byte("wire")}
	encoded, err := EncodeCommand(command)
	require.NoError(t, err)
	decoded, err := DecodeCommand(encoded)
	require.NoError(t, err)
	require.Equal(t, command, decoded)
}

func TestBusinessStore_CapacityIsolation(t *testing.T) {
	var store Store
	value := make([]byte, maxValueBytes)
	for i := range 31 {
		require.True(t, apply(t, &store, Command{Operation: Put, Key: fmt.Sprint("coord/", i), Value: value}).Applied)
	}
	for i := range 15 {
		key, err := BusinessKey("app", fmt.Sprint(i))
		require.NoError(t, err)
		require.True(t, apply(t, &store, Command{Operation: BusinessPut, Key: key, Value: value}).Applied, "协调状态接近满额不消耗业务额度")
	}
	overflow, _ := BusinessKey("app", "overflow")
	require.ErrorIs(t, apply(t, &store, Command{Operation: BusinessPut, Key: overflow, Value: value}).Err, ErrCapacity)
	require.True(t, apply(t, &store, Command{Operation: Put, Key: "coord/remaining", Value: []byte("available")}).Applied)
	// 检查点同时容纳两种状态，恢复后额度不能串用或丢失。
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, store.bytes, restored.bytes)
	require.Equal(t, store.businessBytes, restored.businessBytes)
	require.ErrorIs(t, apply(t, restored, Command{Operation: BusinessPut, Key: overflow, Value: value}).Err, ErrCapacity)
	key, _ := BusinessKey("app", "0")
	record, _ := restored.Get(key)
	require.True(t, apply(t, restored, Command{Operation: BusinessPut, Key: key, ExpectedRevision: record.Revision}).Applied)
	require.True(t, apply(t, restored, Command{Operation: BusinessPut, Key: overflow, Value: value}).Applied)
	require.Less(t, len(restored.Snapshot()), maxSnapshotBytes)
}

func TestBusinessStore_EntryIsolation(t *testing.T) {
	var store Store
	for i := range maxBusinessEntries {
		key, _ := BusinessKey("app", fmt.Sprint(i))
		require.True(t, apply(t, &store, Command{Operation: BusinessPut, Key: key}).Applied)
	}
	key, _ := BusinessKey("app", "extra")
	require.ErrorIs(t, apply(t, &store, Command{Operation: BusinessPut, Key: key}).Err, ErrCapacity)
	for i := range maxEntries {
		require.True(t, apply(t, &store, Command{Operation: Put, Key: fmt.Sprint("coord/", i)}).Applied)
	}
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, maxBusinessEntries, restored.businessEntries)
	require.Len(t, restored.records, maxEntries+maxBusinessEntries)
	require.ErrorIs(t, apply(t, restored, Command{Operation: Put, Key: "coord/extra"}).Err, ErrCapacity)
	old, _ := BusinessKey("app", "0")
	record, _ := restored.Get(old)
	require.True(t, apply(t, restored, Command{Operation: BusinessDelete, Key: old, ExpectedRevision: record.Revision}).Applied)
	require.True(t, apply(t, restored, Command{Operation: BusinessPut, Key: key}).Applied)
}

func BenchmarkBusinessStore_CompareAndSwap(b *testing.B) {
	var store Store
	key, _ := BusinessKey("rooms", "one")
	command := Command{Operation: BusinessPut, Key: key, Value: []byte("value")}
	b.ReportAllocs()
	for b.Loop() {
		result, err := store.Apply(store.Index()+1, command)
		if err != nil || !result.Applied {
			b.Fatal(result, err)
		}
		command.ExpectedRevision = result.Revision
	}
}
