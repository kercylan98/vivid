package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func clusterBackupFixture(t *testing.T) (string, RaftConfig, string, VirtualOwner) {
	t.Helper()
	config := RaftConfig{GroupID: "backup-source", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "old:9101"}}}
	source := filepath.Join(t.TempDir(), "source.wal")
	storage, err := CreateRaftStorage(source, config)
	require.NoError(t, err)
	store := new(Store)
	appendCommand := func(command Command, committed bool) {
		t.Helper()
		data, err := EncodeCommand(command)
		require.NoError(t, err)
		index := storage.state.lastIndex() + 1
		commit := storage.state.hard.Commit
		if committed {
			commit = index
		}
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 7, Vote: 1, Commit: commit}, Entries: []RaftEntry{{Index: index, Term: 7, Data: data}}}))
		if committed {
			result, err := store.Apply(index, command)
			require.NoError(t, err)
			require.True(t, result.Applied)
		}
	}
	registration, err := RegisterMembersCommand(0, config.Registration)
	require.NoError(t, err)
	appendCommand(registration, true)
	owner, err := NewVirtualOwner("old:9101")
	require.NoError(t, err)
	session, err := (VirtualSession{Owner: owner, FailureTimeout: time.Second}).Command()
	require.NoError(t, err)
	appendCommand(session, true)
	claim, err := ClaimVirtualOwnership("counter/a", "bob%", owner, 0)
	require.NoError(t, err)
	appendCommand(claim.Request(0).Command, true)
	ownership := VirtualOwnership{Kind: "counter/a", Name: "bob%", Owner: owner, Generation: 3}
	state, err := VirtualStateCommand(ownership, 0, []byte("committed"))
	require.NoError(t, err)
	appendCommand(state, true)
	kvKey, err := BusinessKey("rooms", "one")
	require.NoError(t, err)
	appendCommand(Command{Operation: BusinessPut, Key: kvKey, Value: []byte("before-checkpoint")}, true)
	kvRevision := store.Index()
	require.NoError(t, storage.Compact(store.Snapshot()))
	state, err = VirtualStateCommand(ownership, 4, []byte("committed"))
	require.NoError(t, err)
	appendCommand(state, true)
	stateRevision := store.Index()
	appendCommand(Command{Operation: BusinessPut, Key: kvKey, ExpectedRevision: kvRevision, Value: []byte("committed-kv")}, true)
	kvRevision = store.Index()
	emptyKey, err := BusinessKey("rooms", "empty")
	require.NoError(t, err)
	appendCommand(Command{Operation: BusinessPut, Key: emptyKey}, true)
	otherKey, err := BusinessKey("other", "one")
	require.NoError(t, err)
	appendCommand(Command{Operation: BusinessPut, Key: otherKey, Value: []byte("other-namespace")}, true)
	deletedKey, err := BusinessKey("rooms", "deleted")
	require.NoError(t, err)
	appendCommand(Command{Operation: BusinessPut, Key: deletedKey}, true)
	appendCommand(Command{Operation: BusinessDelete, Key: deletedKey, ExpectedRevision: store.Index()}, true)
	appendCommand(Command{Operation: Put, Key: "application-private", Value: []byte("not virtual state")}, true)
	state, err = VirtualStateCommand(ownership, stateRevision, []byte("uncommitted"))
	require.NoError(t, err)
	appendCommand(state, false)
	appendCommand(Command{Operation: BusinessPut, Key: kvKey, ExpectedRevision: kvRevision, Value: []byte("uncommitted-kv")}, false)
	backup := filepath.Join(t.TempDir(), "business.backup")
	require.ErrorIs(t, ExportClusterBackup(backup, source, config), ErrJournalInUse)
	require.NoError(t, storage.Close())
	require.NoError(t, ExportClusterBackup(backup, source, config))
	return backup, config, state.Key, owner
}

func TestClusterBackup_NewGroupCanCommitAndRecoverAgain(t *testing.T) {
	backup, _, key, _ := clusterBackupFixture(t)
	config := newClusterBackupTarget()
	config.Voters, config.Learners = []uint64{10}, []uint64{20}
	path := filepath.Join(t.TempDir(), "continued.wal")
	require.NoError(t, RestoreClusterBackup(backup, path, config))
	storage, err := OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	store, err := replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	owner, err := NewVirtualOwner("new:9201")
	require.NoError(t, err)
	commit := func(command Command) {
		t.Helper()
		data, err := EncodeCommand(command)
		require.NoError(t, err)
		_, _, err = node.Propose(data)
		require.NoError(t, err)
		store, err = replayRaftStore(node, store, func(_ RaftEntry, result Result) {
			require.True(t, result.Applied)
		})
		require.NoError(t, err)
	}
	session, err := (VirtualSession{Owner: owner, FailureTimeout: time.Second, OpenedAt: store.Index()}).Command()
	require.NoError(t, err)
	commit(session)
	claim, err := ClaimVirtualOwnership("counter/a", "bob%", owner, 0)
	require.NoError(t, err)
	commit(claim.Request(0).Command)
	state, err := VirtualStateCommand(VirtualOwnership{Kind: "counter/a", Name: "bob%", Owner: owner, Generation: store.Index()}, 1, []byte("new-group-update"))
	require.NoError(t, err)
	commit(state)
	require.NoError(t, storage.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	defer storage.Close()
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	store, err = replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	record, exists := store.Get(key)
	value, _, err := ReadVirtualState(key, RaftRuntimeRecord{Record: record, Exists: exists, Term: node.hard.Term, Index: store.Index()})
	require.NoError(t, err)
	require.Equal(t, []byte("new-group-update"), value)
	kvKey, err := BusinessKey("rooms", "one")
	require.NoError(t, err)
	kv, exists := store.Get(kvKey)
	require.True(t, exists)
	require.Equal(t, "committed-kv", string(kv.Value))
	require.EqualValues(t, 1, kv.Revision)
}

func newClusterBackupTarget() RaftConfig {
	return RaftConfig{GroupID: "backup-recovered", NodeID: 10, Voters: []uint64{10, 20}, Registration: []RegisteredMember{{ID: 10, Address: "new:9201"}, {ID: 20, Address: "new:9202"}}}
}

func TestClusterBackup_PersistentNewGroup(t *testing.T) {
	backup, original, key, oldOwner := clusterBackupFixture(t)
	config := newClusterBackupTarget()
	var snapshots [][]byte
	for _, id := range []uint64{10, 20} {
		config.NodeID = id
		path := filepath.Join(t.TempDir(), "restored.wal")
		require.NoError(t, RestoreClusterBackup(backup, path, config))
		storage, err := OpenRaftStorage(path, config)
		require.NoError(t, err)
		hard, err := storage.State()
		require.NoError(t, err)
		require.Equal(t, RaftHardState{Term: 1, Commit: 1}, hard)
		node, err := NewRaftNode(storage)
		require.NoError(t, err)
		store, err := replayRaftStore(node, new(Store), nil)
		require.NoError(t, err)
		require.Len(t, store.records, 5, "仅新成员登记、虚拟状态与三条业务 KV")
		kvKey, err := BusinessKey("rooms", "one")
		require.NoError(t, err)
		kv, exists := store.Get(kvKey)
		require.True(t, exists)
		require.Equal(t, Record{Value: []byte("committed-kv"), Revision: 1}, kv)
		for _, namespace := range []string{"rooms", "other"} {
			name, expected := "empty", ""
			if namespace == "other" {
				name, expected = "one", "other-namespace"
			}
			key, err := BusinessKey(namespace, name)
			require.NoError(t, err)
			record, found := store.Get(key)
			require.True(t, found)
			require.Equal(t, expected, string(record.Value))
		}
		deleted, err := BusinessKey("rooms", "deleted")
		require.NoError(t, err)
		_, exists = store.Get(deleted)
		require.False(t, exists)
		require.Equal(t, 3, store.businessEntries)
		record, exists := store.Get(key)
		value, revision, err := ReadVirtualState(key, RaftRuntimeRecord{Record: record, Exists: exists, Index: store.Index(), Term: 1})
		require.NoError(t, err)
		require.Equal(t, []byte("committed"), value)
		require.EqualValues(t, 1, revision)
		require.Equal(t, [virtualStateHeader]byte{}, [virtualStateHeader]byte(record.Value))
		snapshots = append(snapshots, store.Snapshot())
		_, exists = store.Get(VirtualSessionKey(oldOwner.InstanceID))
		require.False(t, exists)
		_, exists = store.Get(virtualOwnershipPrefix + key[len(virtualStatePrefix):])
		require.False(t, exists)
		_, exists = store.Get("application-private")
		require.False(t, exists)
		_, err = node.Step(RaftMessage{Cluster: raftGroupToken(original), From: 1, To: id, Type: RaftAppendRequest, Term: 99, Request: 1})
		require.ErrorIs(t, err, ErrInvalidRaftMessage, "原组报文不能进入新组")
		require.ErrorIs(t, RestoreClusterBackup(backup, path, config), ErrJournalInUse)
		require.NoError(t, storage.Close())
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		require.ErrorIs(t, RestoreClusterBackup(backup, path, config), os.ErrExist)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, before, after)
		storage, err = OpenRaftStorage(path, config)
		require.NoError(t, err)
		require.NoError(t, storage.Close(), "最终发布文件可独立重新打开")
	}
	require.Equal(t, snapshots[0], snapshots[1], "不同初始节点必须从相同状态开始")
	config = newClusterBackupTarget()
	config.GroupID = original.GroupID
	path := filepath.Join(t.TempDir(), "same.wal")
	require.ErrorIs(t, RestoreClusterBackup(backup, path, config), ErrRaftIdentity)
	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func backupTestBytes(group string, snapshot []byte) []byte {
	data := append([]byte(clusterBackupMagic), make([]byte, sha256.Size)...)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(group)))
	data = append(data, group...)
	data = binary.LittleEndian.AppendUint64(data, 5)
	data = append(data, snapshot...)
	digest := sha256.Sum256(data[len(clusterBackupMagic)+sha256.Size:])
	copy(data[len(clusterBackupMagic):], digest[:])
	return data
}

func TestClusterBackup_ValidationAndCapacity(t *testing.T) {
	backup, _, _, _ := clusterBackupFixture(t)
	data, err := os.ReadFile(backup)
	require.NoError(t, err)
	for _, length := range []int{0, 8, 42, len(data) - 1} {
		_, _, err := decodeClusterBackup(data[:length])
		require.ErrorIs(t, err, ErrInvalidClusterBackup)
	}
	damaged := bytes.Clone(data)
	damaged[len(damaged)-1] ^= 1
	_, _, err = decodeClusterBackup(damaged)
	require.ErrorIs(t, err, ErrInvalidClusterBackup)
	_, _, err = decodeClusterBackup(append(bytes.Clone(data), 0))
	require.ErrorIs(t, err, ErrInvalidClusterBackup)
	// 即使两层校验和有效，也不能夹带框架记录或任意状态机记录。
	store := &Store{index: 1, records: map[string]Record{"private": {Value: nil, Revision: 1}}, bytes: 7}
	_, _, err = decodeClusterBackup(backupTestBytes("source", store.Snapshot()))
	require.ErrorIs(t, err, ErrInvalidClusterBackup)
	// 分配前检查条数及累计容量，不接受超限快照。
	snapshot := (&Store{index: 1}).Snapshot()
	binary.LittleEndian.PutUint32(snapshot[len(snapshotHeader)+sha256.Size+12:], maxEntries+1)
	digest := sha256.Sum256(snapshot[len(snapshotHeader)+sha256.Size:])
	copy(snapshot[len(snapshotHeader):], digest[:])
	_, _, err = decodeClusterBackup(backupTestBytes("source", snapshot))
	require.ErrorIs(t, err, ErrInvalidClusterBackup)
	store = &Store{index: 1, records: make(map[string]Record)}
	for i := 0; store.bytes < maxStateBytes; i++ {
		key, err := VirtualStateKey("capacity", fmt.Sprint(i))
		require.NoError(t, err)
		size := min(virtualStateHeader+DefaultVirtualStateBytes, maxStateBytes-store.bytes-len(key))
		require.GreaterOrEqual(t, size, virtualStateHeader)
		store.records[key] = Record{Value: make([]byte, size), Revision: 1}
		store.bytes += len(key) + size
	}
	full := filepath.Join(t.TempDir(), "full.backup")
	require.NoError(t, os.WriteFile(full, backupTestBytes("source", store.Snapshot()), 0600))
	target := filepath.Join(t.TempDir(), "full.wal")
	require.ErrorIs(t, RestoreClusterBackup(full, target, newClusterBackupTarget()), ErrCapacity, "须为新登记预留容量")
	_, err = os.Stat(target)
	require.ErrorIs(t, err, os.ErrNotExist)
	large := filepath.Join(t.TempDir(), "oversize.backup")
	file, err := os.Create(large)
	require.NoError(t, err)
	require.NoError(t, file.Truncate(maxSnapshotBytes+1024))
	require.NoError(t, file.Close())
	_, err = readClusterBackup(large)
	require.ErrorIs(t, err, ErrInvalidClusterBackup)
}

func TestClusterBackup_PublicationBoundary(t *testing.T) {
	backup, _, _, _ := clusterBackupFixture(t)
	for _, stop := range []string{"snapshot", "candidate", "published"} {
		t.Run(stop, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "restored.wal")
			config := newClusterBackupTarget()
			err := restoreClusterBackup(backup, path, config, func(stage string) error {
				if stage == stop {
					return io.ErrUnexpectedEOF
				}
				return nil
			})
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			storage, err := OpenRaftStorage(path, config)
			if stop != "published" {
				require.ErrorIs(t, err, os.ErrNotExist)
				require.NoError(t, RestoreClusterBackup(backup, path, config), "无入口时显式重试可复用已刷盘快照")
				return
			}
			require.NoError(t, err)
			defer storage.Close()
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			store, err := replayRaftStore(node, new(Store), nil)
			require.NoError(t, err)
			require.Len(t, store.records, 5, "发布之后恢复完整状态，不出现空新组")
		})
	}
	before, err := os.ReadFile(backup)
	require.NoError(t, err)
	require.True(t, errors.Is(publishClusterBackup(backup, []byte("overwrite")), os.ErrExist))
	after, err := os.ReadFile(backup)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestClusterBackup_KVCapacityDoesNotBlockNewRegistration(t *testing.T) {
	for _, entries := range []bool{false, true} {
		t.Run(fmt.Sprint("entries=", entries), func(t *testing.T) {
			store := &Store{index: 1, records: make(map[string]Record)}
			for i := 0; ; i++ {
				key, err := BusinessKey("app", fmt.Sprint(i))
				require.NoError(t, err)
				size := 0
				if !entries {
					size = min(maxValueBytes, maxBusinessBytes-store.businessBytes-len(key))
				}
				require.GreaterOrEqual(t, size, 0)
				store.records[key] = Record{Value: make([]byte, size), Revision: 1}
				store.bytes += len(key) + size
				store.businessBytes += len(key) + size
				store.businessEntries++
				if entries && store.businessEntries == maxBusinessEntries || !entries && store.businessBytes == maxBusinessBytes {
					break
				}
			}
			backup := filepath.Join(t.TempDir(), "full-kv.backup")
			require.NoError(t, os.WriteFile(backup, backupTestBytes("source", store.Snapshot()), 0600))
			path := filepath.Join(t.TempDir(), "restored.wal")
			config := newClusterBackupTarget()
			require.NoError(t, RestoreClusterBackup(backup, path, config), "KV 满额仍能登记新集群成员")
			storage, err := OpenRaftStorage(path, config)
			require.NoError(t, err)
			defer storage.Close()
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			restored, err := replayRaftStore(node, new(Store), nil)
			require.NoError(t, err)
			require.Equal(t, store.businessBytes, restored.businessBytes)
			require.Equal(t, store.businessEntries, restored.businessEntries)
			require.Len(t, restored.records, len(store.records)+1)
			key, _ := BusinessKey("app", "overflow")
			require.ErrorIs(t, apply(t, restored, Command{Operation: BusinessPut, Key: key}).Err, ErrCapacity)
		})
	}
}

func TestClusterBackup_RejectsInternalRecordsAndOldFormat(t *testing.T) {
	for _, key := range []string{memberRegistrationKey, memberReplacementKey, virtualOwnershipPrefix + "worker/one", virtualSessionPrefix + "bad", learnerReservationPrefix + "1"} {
		var store Store
		store.index = 1
		store.records = map[string]Record{key: {Value: []byte("forged"), Revision: 1}}
		store.bytes = len(key) + len("forged")
		_, _, err := decodeClusterBackup(backupTestBytes("source", store.Snapshot()))
		require.ErrorIs(t, err, ErrInvalidClusterBackup)
	}
	key, _ := BusinessKey("app", "one")
	store := &Store{index: 2, records: map[string]Record{key: {Revision: 2}}, bytes: len(key), businessBytes: len(key), businessEntries: 1}
	_, _, err := decodeClusterBackup(backupTestBytes("source", store.Snapshot()))
	require.ErrorIs(t, err, ErrInvalidClusterBackup, "备份仅接受已重置的版本")
	old := backupTestBytes("source", (&Store{index: 1}).Snapshot())
	copy(old, "VIVIDVB1")
	_, _, err = decodeClusterBackup(old)
	require.ErrorIs(t, err, ErrInvalidClusterBackup, "不能将范围不完整的旧备份当作统一备份")
}
