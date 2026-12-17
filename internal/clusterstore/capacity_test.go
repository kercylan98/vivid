package clusterstore

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestStoragePolicy_AdmissionDeleteAndSnapshot(t *testing.T) {
	key, err := BusinessKey("rooms", "one")
	require.NoError(t, err)
	other, err := BusinessKey("rooms", "two")
	require.NoError(t, err)
	limits := vivid.ClusterStorageOptions{Bytes: len(key) + 4, Entries: 1, ValueBytes: 4}
	store := &Store{limits: limits}
	first := apply(t, store, Command{Operation: BusinessPut, Key: key, Value: []byte("data")})
	require.True(t, first.Applied)
	require.ErrorIs(t, apply(t, store, Command{Operation: BusinessPut, Key: other}).Err, ErrCapacity)
	require.ErrorIs(t, apply(t, store, Command{Operation: BusinessPut, Key: key, ExpectedRevision: first.Revision, Value: []byte("large")}).Err, ErrCapacity)
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, limits.Effective(), restored.storagePolicy())
	require.Equal(t, store.Snapshot(), restored.Snapshot())
	require.True(t, apply(t, restored, Command{Operation: BusinessDelete, Key: key, ExpectedRevision: first.Revision}).Applied)
	next := apply(t, restored, Command{Operation: BusinessPut, Key: other, Value: []byte("next")})
	require.True(t, next.Applied)
	require.Greater(t, next.Revision, first.Revision)
	// 业务额度满时仍可登记独立的协调记录。
	require.True(t, apply(t, restored, Command{Operation: Put, Key: "control", Value: []byte("alive")}).Applied)
}

func TestStoragePolicy_LargerActorStateAndFence(t *testing.T) {
	store := &Store{limits: vivid.ClusterStorageOptions{ActorStateBytes: 128 << 10}}
	owner, err := NewVirtualOwner("node.example:9001")
	require.NoError(t, err)
	session, ok := applyVirtualSession(t, store, VirtualSession{Owner: owner, FailureTimeout: time.Second})
	require.True(t, ok)
	claim, err := ClaimVirtualOwnership("counter", "large", owner, 0)
	require.NoError(t, err)
	generation := apply(t, store, claim.Request(0).Command).Revision
	ownership := VirtualOwnership{Kind: "counter", Name: "large", Owner: owner, Generation: generation}
	command, err := VirtualStateCommand(ownership, 0, bytes.Repeat([]byte{7}, 128<<10))
	require.NoError(t, err)
	result := apply(t, store, command)
	require.True(t, result.Applied)
	store, err = Restore(store.Snapshot())
	require.NoError(t, err)
	record, _ := store.Get(command.Key)
	require.Len(t, record.Value, virtualStateHeader+128<<10)
	command.ExpectedRevision = result.Revision
	command.Value = append(command.Value, 1)
	require.ErrorIs(t, apply(t, store, command).Err, ErrCapacity)
	command.Value = command.Value[:len(command.Value)-1]
	session.Fenced = true
	_, ok = applyVirtualSession(t, store, session)
	require.True(t, ok)
	require.False(t, apply(t, store, command).Applied, "容量扩展不能改变会话隔离")
	// 同一合法协议命令在默认业务保护值下仍明确拒绝。
	store.limits = vivid.ClusterStorageOptions{}
	_, err = Restore(store.Snapshot())
	require.ErrorIs(t, err, ErrInvalidSnapshot)
}

func TestStoragePolicy_IdentityRecoveryAndSnapshotInstall(t *testing.T) {
	config := RaftConfig{GroupID: "policy", NodeID: 1, Voters: []uint64{1}, Storage: vivid.ClusterStorageOptions{Bytes: 32 << 20}}
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	store, err := replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	require.Equal(t, config.Storage.Effective(), store.storagePolicy())
	require.NoError(t, storage.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	changed := config
	changed.Storage.Bytes = 64 << 20
	_, err = OpenRaftStorage(path, changed)
	require.ErrorIs(t, err, ErrRaftIdentity)
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	store, err = replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	require.Equal(t, config.Storage.Effective(), store.storagePolicy())
	require.NoError(t, storage.Close())
	wrong := &Store{index: 2}
	target, err := CreateRaftStorage(filepath.Join(t.TempDir(), "target.wal"), config)
	require.NoError(t, err)
	defer target.Close()
	require.NoError(t, target.Save(RaftUpdate{HardState: RaftHardState{Term: 1}}))
	require.ErrorIs(t, target.InstallSnapshot(RaftSnapshot{Index: 2, Term: 1, Data: wrong.Snapshot()}), ErrRaftIdentity)
	// 传输前的初始组令牌同样绑定策略，不能等分歧日志应用后才发现。
	first, err := RaftControlGroup(config)
	require.NoError(t, err)
	second, err := RaftControlGroup(changed)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
}

func TestStoragePolicy_BackupAllowsNewGroupCapacity(t *testing.T) {
	backup, _, _, _ := clusterBackupFixture(t)
	config := newClusterBackupTarget()
	config.Storage = vivid.ClusterStorageOptions{Bytes: 32 << 20, ActorStateBytes: 128 << 10}
	target := filepath.Join(t.TempDir(), "expanded.wal")
	require.NoError(t, RestoreClusterBackup(backup, target, config))
	storage, err := OpenRaftStorage(target, config)
	require.NoError(t, err)
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	store, err := replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	require.Equal(t, config.Storage.Effective(), store.storagePolicy())
	require.NotEmpty(t, store.records)
	require.NoError(t, storage.Close())
	for _, limits := range []vivid.ClusterStorageOptions{{Bytes: 1}, {Entries: 1}, {ValueBytes: 1}, {ActorStateBytes: 1}} {
		config.Storage = limits
		path := filepath.Join(t.TempDir(), "insufficient.wal")
		require.ErrorIs(t, RestoreClusterBackup(backup, path, config), ErrCapacity)
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), "不足额度不得发布目标 WAL")
	}
}

func TestStoragePolicy_SnapshotBeyondOldTransportBound(t *testing.T) {
	config := RaftConfig{GroupID: "large-policy", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2}, Storage: vivid.ClusterStorageOptions{Bytes: 80 << 20}}
	sourcePath := filepath.Join(t.TempDir(), "source.wal")
	source, err := CreateRaftStorage(sourcePath, config)
	require.NoError(t, err)
	defer source.Close()
	leader, err := NewRaftNode(source)
	require.NoError(t, err)
	_, err = leader.Campaign()
	require.NoError(t, err)
	store, err := replayRaftStore(leader, new(Store), nil)
	require.NoError(t, err)
	value := make([]byte, maxValueBytes)
	for i := range 65 {
		key, err := BusinessKey("scale", strconv.Itoa(i))
		require.NoError(t, err)
		proposeCommand(t, leader, Command{Operation: BusinessPut, Key: key, Value: value})
		store, err = replayRaftStore(leader, store, nil)
		require.NoError(t, err)
		if i == 31 {
			require.NoError(t, leader.Compact(store.Snapshot()), "真实日志达到保留额度前压缩，不能省略持久化")
		}
	}
	image := store.Snapshot()
	require.Greater(t, len(image), 64<<20)
	require.NoError(t, leader.Compact(image))
	restored, err := Restore(image)
	require.NoError(t, err)
	require.Equal(t, store.storagePolicy(), restored.storagePolicy())
	require.Len(t, restored.records, 65)
	require.Equal(t, store.businessBytes, restored.businessBytes)
	config.NodeID = 2
	targetPath := filepath.Join(t.TempDir(), "target.wal")
	target, err := CreateRaftStorage(targetPath, config)
	require.NoError(t, err)
	receiverNode, err := NewRaftNode(target)
	require.NoError(t, err)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	sender, err := NewRaftSnapshotTransfer(leader, budget)
	require.NoError(t, err)
	defer sender.Close()
	receiver, err := NewRaftSnapshotTransfer(receiverNode, budget)
	require.NoError(t, err)
	defer receiver.Close()
	now := time.Now()
	frame, err := sender.Send(2, now)
	require.NoError(t, err)
	for count := 0; frame != nil; count++ {
		require.Less(t, count, 300)
		ack, messages, err := receiver.Step(decodeTransferFrame(t, frame), now)
		require.NoError(t, err)
		require.Empty(t, messages)
		frame.Release()
		frame, _, err = sender.Step(decodeTransferFrame(t, ack), now)
		require.NoError(t, err)
		ack.Release()
	}
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
	require.NoError(t, target.Close())
	target, err = OpenRaftStorage(targetPath, config)
	require.NoError(t, err)
	defer target.Close()
	receiverNode, err = NewRaftNode(target)
	require.NoError(t, err)
	restored, err = replayRaftStore(receiverNode, new(Store), nil)
	require.NoError(t, err)
	require.Equal(t, store.Snapshot(), restored.Snapshot(), "超出原快照硬边界的状态经过真实接收安装和 WAL 重启后完整保留")
}
