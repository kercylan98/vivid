package clusterstore

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// configurationApplyEntries 在两次变更间穿插 CAS、删除重建与跨批次后缀，最后移除本地节点。
func configurationApplyEntries(t testing.TB) (RaftConfig, []RaftEntry) {
	t.Helper()
	config, err := normalizeRaftConfig(knownConfigurationConfig())
	require.NoError(t, err)
	first, err := encodeRaftConfigurationChange(config, []uint64{1, 4, 5}, []uint64{2, 3})
	require.NoError(t, err)
	next := config
	next.Version, next.Voters, next.Learners = 2, []uint64{1, 4, 5}, []uint64{2, 3}
	second, err := encodeRaftConfigurationChange(next, []uint64{4, 5}, []uint64{2, 3})
	require.NoError(t, err)
	entries := []RaftEntry{{Index: 1, Term: 1}}
	command := func(value Command) {
		data, err := EncodeCommand(value)
		require.NoError(t, err)
		entries = append(entries, RaftEntry{Index: uint64(len(entries) + 1), Term: 1, Data: data})
	}
	configuration := func(kind RaftEntryType, data []byte) {
		entries = append(entries, RaftEntry{Index: uint64(len(entries) + 1), Term: 1, Type: kind, Data: data})
	}
	command(Command{Operation: Put, Key: "owner", Value: []byte("a")})
	configuration(RaftEntryConfiguration, first)
	command(Command{Operation: Put, Key: "owner", Value: []byte("conflict")})
	configuration(RaftEntryConfigurationFinal, first)
	command(Command{Operation: Delete, Key: "owner", ExpectedRevision: 2})
	command(Command{Operation: Put, Key: "owner", Value: []byte("b")})
	configuration(RaftEntryConfiguration, second)
	configuration(RaftEntryConfigurationFinal, second)
	command(Command{Operation: Put, Key: "opaque", Value: first})
	for i := range 70 {
		command(Command{Operation: Put, Key: fmt.Sprint(i), Value: []byte("suffix")})
	}
	// 格式错误但未提交的尾部不能被应用或阻断已提交前缀恢复。
	entries = append(entries, RaftEntry{Index: uint64(len(entries) + 1), Term: 1, Data: []byte("uncommitted")})
	return config, entries
}

func checkConfigurationApplyStore(t testing.TB, store *Store) {
	t.Helper()
	require.EqualValues(t, 80, store.Index())
	record, exists := store.Get("owner")
	require.True(t, exists)
	require.Equal(t, Record{Value: []byte("b"), Revision: 7}, record, "配置和 CAS 失败消耗位置，但不修改业务版本")
	for i := range 70 {
		record, exists = store.Get(fmt.Sprint(i))
		require.True(t, exists)
		require.Equal(t, Record{Value: []byte("suffix"), Revision: uint64(11 + i)}, record)
	}
	_, entries := configurationApplyEntries(t)
	record, exists = store.Get("opaque")
	require.True(t, exists)
	require.Equal(t, entries[2].Data, record.Value, "普通命令可以保存配置字节，不按前缀改变用途")
}

func TestRaftApplyConfiguration_SequentialWAL(t *testing.T) {
	config, entries := configurationApplyEntries(t)
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "node.wal"), config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 80}, Entries: entries}))
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	before, hard, role := node.configuration, node.hard, node.role
	var consumed []uint64
	store, err := replayRaftStore(node, &Store{}, func(entry RaftEntry, result Result) {
		consumed = append(consumed, entry.Index)
		if entry.Index == 4 {
			require.Equal(t, Result{Revision: 2}, result)
		}
		if entry.Type != RaftEntryNormal {
			require.Equal(t, Result{Applied: true}, result, "配置仅消费位置，不产生业务版本")
		}
	})
	require.NoError(t, err)
	checkConfigurationApplyStore(t, store)
	require.Len(t, consumed, 80)
	for i, index := range consumed {
		require.EqualValues(t, i+1, index)
	}
	require.Same(t, before, node.configuration, "业务应用不能再次切换投票权")
	require.Equal(t, hard, node.hard)
	require.Equal(t, role, node.role)
	unchanged, err := replayRaftStore(node, store, func(RaftEntry, Result) { t.Fatal("不得重复通知已应用条目") })
	require.NoError(t, err)
	require.Same(t, store, unchanged)
}

func TestRaftApplyConfiguration_CheckpointAndSuffix(t *testing.T) {
	for _, index := range []uint64{2, 3, 5, 8, 9, 80} {
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			config, entries := configurationApplyEntries(t)
			path := filepath.Join(t.TempDir(), "node.wal")
			storage, err := CreateRaftStorage(path, config)
			require.NoError(t, err)
			t.Cleanup(func() { storage.Close() })
			require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: index}, Entries: entries[:index]}))
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			prefix, err := replayRaftStore(node, &Store{}, nil)
			require.NoError(t, err)
			require.Equal(t, index, prefix.Index())
			require.NoError(t, node.Compact(prefix.Snapshot()))
			require.NoError(t, storage.Close())
			storage, err = OpenRaftStorage(path, config)
			require.NoError(t, err)
			require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 80}, Entries: entries[index:]}))
			node, err = NewRaftNode(storage)
			require.NoError(t, err)
			var consumed []uint64
			store, err := replayRaftStore(node, &Store{}, func(entry RaftEntry, _ Result) { consumed = append(consumed, entry.Index) })
			require.NoError(t, err)
			checkConfigurationApplyStore(t, store)
			require.Len(t, consumed, 80-int(index), "快照没有逐条执行结果，不能伪造旧命令回执")
			for i, actual := range consumed {
				require.Equal(t, index+uint64(i)+1, actual)
			}
			require.EqualValues(t, 3, node.configurationVersion())
			require.False(t, node.member(1), "被移除副本仍须恢复已提交业务状态")
			// 已恢复的数据不能借用导出快照或查询结果的底层存储。
			snapshot, err := node.Snapshot()
			require.NoError(t, err)
			clear(snapshot.Data)
			record, _ := store.Get("owner")
			clear(record.Value)
			checkConfigurationApplyStore(t, store)
		})
	}
}

type applySnapshotStorage struct {
	raftNodeStorage
	snapshot RaftSnapshot
	err      error
}

func (s *applySnapshotStorage) Snapshot() (RaftSnapshot, error) { return s.snapshot, s.err }

func TestRaftApplyConfiguration_InvalidSnapshotPreservesStore(t *testing.T) {
	for _, name := range []string{"read", "index", "term", "stale", "future", "truncated", "metadata", "group", "bare", "body", "body-index"} {
		t.Run(name, func(t *testing.T) {
			network := configurationSnapshotNetwork(t, true, 0)
			node := network.nodes[4]
			snapshot, err := node.Snapshot()
			require.NoError(t, err)
			backend := &applySnapshotStorage{raftNodeStorage: node.storage, snapshot: snapshot}
			node.storage = backend
			body, metadata, err := splitRaftSnapshot(snapshot)
			require.NoError(t, err)
			switch name {
			case "read":
				backend.err = io.ErrUnexpectedEOF
			case "index":
				backend.snapshot.Index--
			case "term":
				backend.snapshot.Term++
			case "stale":
				backend.snapshot.Index = 0
			case "future":
				backend.snapshot.Index = node.hard.Commit + 1
			case "truncated":
				backend.snapshot.Data = snapshot.Data[:raftSnapshotHeaderBytes-1]
			case "metadata":
				binary.LittleEndian.PutUint16(metadata[48:], 0)
			case "group":
				metadata[8] ^= 1
			case "bare":
				backend.snapshot.Data = body
			case "body":
				body[len(body)-1] ^= 1
			case "body-index":
				wrong := Store{index: snapshot.Index + 1}
				backend.snapshot.Data = append(bytes.Clone(snapshot.Data[:len(snapshot.Data)-len(body)]), wrong.Snapshot()...)
			}
			original := &Store{}
			_, err = original.Apply(1, Command{Operation: Put, Key: "kept", Value: []byte("old")})
			require.NoError(t, err)
			before := original.Snapshot()
			actual, err := replayRaftStore(node, original, func(RaftEntry, Result) { t.Fatal("损坏快照不能产生回执") })
			require.Error(t, err)
			require.Same(t, original, actual)
			require.Equal(t, before, actual.Snapshot())
			if name == "read" {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			}
		})
	}
}

func TestRaftApplyConfiguration_ExecutionIdentity(t *testing.T) {
	for _, kind := range []RaftEntryType{RaftEntryNormal, RaftEntryConfiguration, RaftEntryConfigurationFinal} {
		t.Run(fmt.Sprint(kind), func(t *testing.T) {
			driver, ctx := newExecutionDriver(t)
			driver.executions = map[uint64]raftExecutionWait{2: {sender: ctx.sender, term: 1, deadline: time.Now().Add(time.Minute)}}
			// 同位置、同任期也不能用配置或共识空操作冒充已等待的业务命令。
			driver.appliedExecution(ctx, RaftEntry{Index: 2, Term: 1, Type: kind}, Result{Applied: true}, time.Now())
			require.Len(t, ctx.replies, 1)
			require.ErrorIs(t, ctx.replies[0].Err, ErrRaftOutcomeUnknown)
			require.Equal(t, Result{}, ctx.replies[0].Result)
			require.Empty(t, driver.executions)
			driver.appliedExecution(ctx, RaftEntry{Index: 2, Term: 1, Type: kind}, Result{Applied: true}, time.Now())
			require.Len(t, ctx.replies, 1)
		})
	}
}

func TestRaftApplyConfiguration_InvalidSuffixKeepsRestoredPrefix(t *testing.T) {
	network := configurationSnapshotNetwork(t, true, 0)
	node := network.nodes[4]
	base := node.hard.Commit
	_, out, err := node.Propose([]byte("invalid-business-command"))
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	store, err := replayRaftStore(node, &Store{}, nil)
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.Equal(t, base, store.Index(), "后缀失败须返回已经恢复的状态机，不能丢失快照前缀")
	_, err = replayRaftStore(node, store, nil)
	require.ErrorIs(t, err, ErrInvalidCommand)
}

func TestRaftApplyConfiguration_AllCheckpointBoundaries(t *testing.T) {
	for index := uint64(1); index <= 80; index++ {
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			config, entries := configurationApplyEntries(t)
			disk := &memoryRaftStorage{config: config}
			require.NoError(t, disk.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: index}, Entries: entries[:index]}))
			node, err := newRaftNode(disk)
			require.NoError(t, err)
			prefix, err := replayRaftStore(node, &Store{}, nil)
			require.NoError(t, err)
			require.NoError(t, node.Compact(prefix.Snapshot()))
			require.NoError(t, disk.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 80}, Entries: entries[index:]}))
			node, err = newRaftNode(disk)
			require.NoError(t, err)
			store, err := replayRaftStore(node, &Store{}, nil)
			require.NoError(t, err)
			checkConfigurationApplyStore(t, store)
		})
	}
}
