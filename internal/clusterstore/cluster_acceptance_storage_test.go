package clusterstore

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 验收同时经过真实 WAL、已提交命令应用和快照恢复，不修改容量计数字段制造满盘。
func acceptanceStorageCommit(t *testing.T, storage *RaftStorage, store *Store, commands ...Command) []Result {
	t.Helper()
	hard, err := storage.State()
	require.NoError(t, err)
	entries := make([]RaftEntry, len(commands))
	for i, command := range commands {
		data, err := EncodeCommand(command)
		require.NoError(t, err)
		entries[i] = RaftEntry{Index: store.Index() + uint64(i) + 1, Term: max(hard.Term, 1), Data: data}
	}
	hard.Term = max(hard.Term, 1)
	hard.Commit = entries[len(entries)-1].Index
	require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: entries}))
	results := make([]Result, len(commands))
	for i, command := range commands {
		results[i], err = store.Apply(entries[i].Index, command)
		require.NoError(t, err)
	}
	return results
}

func acceptanceStorageReplay(t *testing.T, storage *RaftStorage) *Store {
	t.Helper()
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	store, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	return store
}

func TestClusterAcceptanceStorageFailure(t *testing.T) {
	for _, mode := range []string{"disk_full", "short_write", "sync"} {
		t.Run(mode, func(t *testing.T) {
			storage, path := createRaftStorage(t)
			store := &Store{}
			first := acceptanceStorageCommit(t, storage, store, Command{Operation: Put, Key: "snapshot", Value: []byte("confirmed snapshot")})[0]
			require.True(t, first.Applied)
			require.NoError(t, storage.Compact(store.Snapshot()))
			second := acceptanceStorageCommit(t, storage, store, Command{Operation: Put, Key: "wal", Value: []byte("confirmed suffix")})[0]
			require.True(t, second.Applied)
			confirmed := store.Snapshot()
			hard, err := storage.State()
			require.NoError(t, err)
			entries, sequence := raftEntries(storage), storage.journal.Sequence()
			fault := &failingJournalFile{journalFile: storage.journal.file}
			storage.journal.file = fault
			expected := error(syscall.ENOSPC)
			switch mode {
			case "disk_full":
				fault.writeErr = &os.PathError{Op: "write", Path: path, Err: syscall.ENOSPC}
			case "short_write":
				fault.writeLimit, expected = journalRecordHeader+1, io.ErrShortWrite
			case "sync":
				fault.syncErr, expected = io.ErrClosedPipe, io.ErrClosedPipe
			}
			data, err := EncodeCommand(Command{Operation: Put, Key: "uncertain", Value: []byte("must not be acknowledged")})
			require.NoError(t, err)
			update := RaftUpdate{HardState: hard, Entries: []RaftEntry{{Index: store.Index() + 1, Term: hard.Term, Data: data}}}
			require.ErrorIs(t, storage.Save(update), expected, "失败写入不能返回成功")
			require.Equal(t, hard, storage.state.hard)
			require.Equal(t, entries, raftEntries(storage), "失败批次不能发布内存日志")
			require.Equal(t, sequence, storage.journal.Sequence())
			writes, syncs := fault.writes, fault.syncs
			fault.writeErr, fault.syncErr, fault.writeLimit = nil, nil, 0
			for range 3 {
				require.ErrorIs(t, storage.Save(update), ErrJournalFailed, "故障消失也须显式重开")
			}
			require.ErrorIs(t, storage.Compact(confirmed), ErrJournalFailed)
			require.Equal(t, writes, fault.writes, "故障后不能继续触碰 WAL")
			require.Equal(t, syncs, fault.syncs)
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, raftTestConfig())
			require.NoError(t, err)
			defer recovered.Close()
			replayed := acceptanceStorageReplay(t, recovered)
			require.Equal(t, confirmed, replayed.Snapshot(), "已确认的快照及 WAL 后缀须全部保留")
			_, exists := replayed.Get("uncertain")
			require.False(t, exists, "完整但未确认的批次也不能越过 Commit 应用")
			last, err := recovered.LastIndex()
			require.NoError(t, err)
			if mode == "sync" {
				require.Equal(t, store.Index()+1, last, "Sync 失败的完整批次可能在恢复后存在")
			} else {
				require.Equal(t, store.Index(), last)
			}
			// 新任期替换未知后缀，业务只在显式恢复之后重新接纳。
			hard.Term++
			hard.Commit = store.Index() + 1
			data, err = EncodeCommand(Command{Operation: Put, Key: "after-recovery", Value: []byte("accepted")})
			require.NoError(t, err)
			require.NoError(t, recovered.Save(RaftUpdate{HardState: hard, Entries: []RaftEntry{{Index: hard.Commit, Term: hard.Term, Data: data}}}))
			replayed = acceptanceStorageReplay(t, recovered)
			record, exists := replayed.Get("after-recovery")
			require.True(t, exists)
			require.Equal(t, []byte("accepted"), record.Value)
			_, exists = replayed.Get("uncertain")
			require.False(t, exists)
		})
	}
}

func TestClusterAcceptanceStorageCapacity(t *testing.T) {
	for _, capacity := range []string{"bytes", "entries"} {
		t.Run(capacity, func(t *testing.T) {
			storage, path := createRaftStorage(t)
			store := &Store{}
			owner := VirtualOwner{Address: "capacity.example:9000", InstanceID: [16]byte{1}}
			session := VirtualSession{Owner: owner, FailureTimeout: time.Second}
			command, err := session.Command()
			require.NoError(t, err)
			session.Revision = acceptanceStorageCommit(t, storage, store, command)[0].Revision
			value := bytes.Repeat([]byte{0x5a}, maxValueBytes)
			for i := 0; ; {
				var commands []Command
				remaining := maxStateBytes - store.bytes
				for len(commands) < 2048 && len(store.records)+len(commands) < maxEntries {
					key := fmt.Sprintf("fill/%05d", i)
					i++
					if capacity == "bytes" {
						if remaining == 0 || len(commands) == 3 {
							break
						}
						size := min(maxValueBytes, remaining-len(key))
						require.GreaterOrEqual(t, size, 0)
						commands = append(commands, Command{Operation: Put, Key: key, Value: value[:size]})
						remaining -= len(key) + size
					} else {
						commands = append(commands, Command{Operation: Put, Key: key})
					}
				}
				if len(commands) == 0 {
					break
				}
				for _, result := range acceptanceStorageCommit(t, storage, store, commands...) {
					require.True(t, result.Applied)
					require.NoError(t, result.Err)
				}
			}
			if capacity == "bytes" {
				require.Equal(t, maxStateBytes, store.bytes)
			} else {
				require.Len(t, store.records, maxEntries)
			}
			// 先释放 Raft 日志容量，后续拒绝须来自业务状态机的容量判据。
			require.NoError(t, storage.Compact(store.Snapshot()))
			before, exists := store.Get("fill/00000")
			require.True(t, exists)
			result := acceptanceStorageCommit(t, storage, store, Command{Operation: Put, Key: "overflow", Value: []byte{1}})[0]
			require.False(t, result.Applied)
			require.ErrorIs(t, result.Err, ErrCapacity)
			if capacity == "bytes" {
				// 使用末条较短记录，单值仍合法而累计容量超限。
				var growthKey string
				for key, record := range store.records {
					if len(key) >= 5 && key[:5] == "fill/" && len(record.Value) < maxValueBytes {
						growthKey = key
						break
					}
				}
				require.NotEmpty(t, growthKey)
				current, exists := store.Get(growthKey)
				require.True(t, exists)
				result = acceptanceStorageCommit(t, storage, store, Command{Operation: Put, Key: growthKey, ExpectedRevision: current.Revision, Value: append(bytes.Clone(current.Value), 1)})[0]
				require.False(t, result.Applied)
				require.ErrorIs(t, result.Err, ErrCapacity)
				require.Equal(t, current.Revision, result.Revision)
				unchanged, exists := store.Get(growthKey)
				require.True(t, exists)
				require.Equal(t, current, unchanged)
			}
			after, exists := store.Get("fill/00000")
			require.True(t, exists)
			require.Equal(t, before, after, "容量拒绝不能覆盖既有值或版本")
			_, exists = store.Get("overflow")
			require.False(t, exists)
			session.Fenced = true
			command, err = session.Command()
			require.NoError(t, err)
			require.True(t, acceptanceStorageCommit(t, storage, store, command)[0].Applied, "容量满时仍允许封禁已有会话")
			require.True(t, acceptanceStorageCommit(t, storage, store, Command{Operation: Delete, Key: "fill/00000", ExpectedRevision: before.Revision})[0].Applied)
			require.NoError(t, storage.Compact(store.Snapshot()))
			require.True(t, acceptanceStorageCommit(t, storage, store, Command{Operation: Put, Key: "overflow", Value: []byte("after release")})[0].Applied)
			expected := store.Snapshot()
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, raftTestConfig())
			require.NoError(t, err)
			defer recovered.Close()
			replayed := acceptanceStorageReplay(t, recovered)
			require.Equal(t, expected, replayed.Snapshot())
			record, exists := replayed.Get(VirtualSessionKey(owner.InstanceID))
			require.True(t, exists)
			restoredSession, err := decodeVirtualSession(record.Value)
			require.NoError(t, err)
			require.True(t, restoredSession.Fenced)
		})
	}
}

func TestClusterAcceptanceStorageSoak(t *testing.T) {
	rounds, seed := 8, int64(0x5eed)
	if value := os.Getenv("VIVID_STORAGE_ACCEPTANCE_ROUNDS"); value != "" {
		parsed, err := strconv.Atoi(value)
		require.NoError(t, err)
		require.Greater(t, parsed, 0)
		require.LessOrEqual(t, parsed, 100000)
		rounds = parsed
	}
	if value := os.Getenv("VIVID_STORAGE_ACCEPTANCE_SEED"); value != "" {
		parsed, err := strconv.ParseInt(value, 0, 64)
		require.NoError(t, err)
		seed = parsed
	}
	t.Logf("storage acceptance seed=%d rounds=%d", seed, rounds)
	random := rand.New(rand.NewSource(seed))
	storage, path := createRaftStorage(t)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	store := &Store{}
	model := make(map[string]Record)
	for round := range rounds {
		for operation := range 32 {
			key := fmt.Sprintf("key/%02d", random.Intn(24))
			current := model[key]
			command := Command{Operation: Put, Key: key, ExpectedRevision: current.Revision}
			command.Value = make([]byte, random.Intn(1024)+1)
			_, err := random.Read(command.Value)
			require.NoError(t, err)
			if random.Intn(4) == 0 {
				command.Operation, command.Value = Delete, nil
			}
			if random.Intn(5) == 0 {
				command.ExpectedRevision++
			}
			result := acceptanceStorageCommit(t, storage, store, command)[0]
			context := fmt.Sprintf("seed=%d round=%d operation=%d key=%s", seed, round, operation, key)
			require.NoError(t, result.Err, context)
			expected := command.ExpectedRevision == current.Revision
			require.Equal(t, expected, result.Applied, context)
			if expected {
				if command.Operation == Delete {
					delete(model, key)
				} else {
					model[key] = Record{Value: bytes.Clone(command.Value), Revision: store.Index()}
				}
			}
		}
		if round%2 == 0 {
			require.NoError(t, storage.Compact(store.Snapshot()), "seed=%d round=%d", seed, round)
		}
		expected := store.Snapshot()
		require.NoError(t, storage.Close())
		var err error
		storage, err = OpenRaftStorage(path, raftTestConfig())
		require.NoError(t, err, "seed=%d round=%d", seed, round)
		store = acceptanceStorageReplay(t, storage)
		require.Equal(t, expected, store.Snapshot(), "seed=%d round=%d", seed, round)
		require.Len(t, store.records, len(model), "seed=%d round=%d", seed, round)
		for key, expected := range model {
			actual, exists := store.Get(key)
			require.True(t, exists, "seed=%d round=%d key=%s", seed, round, key)
			require.Equal(t, expected, actual, "seed=%d round=%d key=%s", seed, round, key)
		}
	}
}
