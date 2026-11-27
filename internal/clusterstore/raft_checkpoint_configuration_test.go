package clusterstore

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func configurationCheckpointFixture(t testing.TB, path string) *RaftStorage {
	t.Helper()
	initial, first, second := raftConfigurationSequence(t)
	third, err := encodeRaftConfigurationChange(RaftConfig{GroupID: initial.GroupID, NodeID: 2, Version: 3, Voters: []uint64{2, 3, 4}}, []uint64{3, 4}, []uint64{2})
	require.NoError(t, err)
	storage, err := CreateRaftStorage(path, initial)
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 10}, Entries: []RaftEntry{
		{Index: 1, Term: 1},
		{Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: first},
		{Index: 3, Term: 1},
		{Index: 4, Term: 1, Type: RaftEntryConfigurationFinal, Data: first},
		{Index: 5, Term: 1},
		{Index: 6, Term: 1, Type: RaftEntryConfiguration, Data: second},
		{Index: 7, Term: 1},
		{Index: 8, Term: 1, Type: RaftEntryConfigurationFinal, Data: second},
		{Index: 9, Term: 1},
		{Index: 10, Term: 1, Type: RaftEntryConfiguration, Data: third},
		{Index: 11, Term: 1, Type: RaftEntryConfigurationFinal, Data: third},
	}}))
	return storage
}

func checkConfigurationCheckpoint(t testing.TB, storage *RaftStorage, index uint64) {
	t.Helper()
	require.Equal(t, index, storage.state.baseIndex)
	base := storage.state.baseConfiguration
	if index == 1 {
		require.Nil(t, base)
		_, err := storage.Snapshot()
		require.NoError(t, err)
		return
	}
	require.NotNil(t, base)
	version, joint := uint64(1), uint64(0)
	switch {
	case index < 4:
		joint = 2
	case index < 6:
		version = 2
	case index < 8:
		version, joint = 2, 6
	case index < 10:
		version = 3
	default:
		version, joint = 3, 10
	}
	require.Equal(t, version, base.stable.Version)
	require.Equal(t, joint, base.jointIndex)
	require.Zero(t, base.finalIndex, "快照边界不能保存其后尚未提交的完成位置")
	require.EqualValues(t, 3, storage.state.configuration.stable.Version)
	require.EqualValues(t, 10, storage.state.configuration.jointIndex)
	require.EqualValues(t, 11, storage.state.configuration.finalIndex, "保留后缀重放后仍须阻止后续变更")
	snapshot, err := storage.Snapshot()
	require.NoError(t, err)
	metadata, err := storage.SnapshotMetadata()
	require.NoError(t, err)
	require.EqualValues(t, len(snapshot.Data), metadata.Size)
	digest, err := snapshotTransferDigest(snapshot)
	require.NoError(t, err)
	require.Equal(t, digest, metadata.Digest)
	configuration, err := storage.ConfigurationIndex()
	require.NoError(t, err)
	require.Equal(t, index, configuration)
	_, err = NewRaftNode(storage)
	require.ErrorIs(t, err, ErrRaftConfigurationUnsupported, "压缩不能绕过尚未实现的配置运行时")
	data, err := storage.readSnapshot(storage.snapshot, index)
	require.NoError(t, err)
	store, err := Restore(data)
	require.NoError(t, err)
	require.Equal(t, index, store.Index())
}

func TestRaftCheckpointConfiguration_EveryBoundary(t *testing.T) {
	for index := uint64(1); index <= 10; index++ {
		path := filepath.Join(t.TempDir(), "configuration.wal")
		storage := configurationCheckpointFixture(t, path)
		t.Cleanup(func() { storage.Close() })
		before := *storage.state.configuration
		entries := raftEntries(storage)
		require.NoError(t, storage.Compact(remoteSnapshot(index, 1).Data))
		checkConfigurationCheckpoint(t, storage, index)
		require.Equal(t, encodeRaftCheckpointConfiguration(&before), encodeRaftCheckpointConfiguration(storage.state.configuration))
		require.Equal(t, before.finalIndex, storage.state.configuration.finalIndex)
		actual := raftEntries(storage)
		require.Len(t, actual, len(entries)-int(index))
		for i, entry := range actual {
			expected := entries[int(index)+i]
			require.Equal(t, expected.Index, entry.Index)
			require.Equal(t, expected.Term, entry.Term)
			require.Equal(t, expected.Type, entry.Type)
			require.True(t, bytes.Equal(expected.Data, entry.Data))
		}
		require.NoError(t, storage.Close())
		var err error
		storage, err = OpenRaftStorage(path, raftTestConfig())
		require.NoError(t, err)
		checkConfigurationCheckpoint(t, storage, index)
	}
}

func TestRaftCheckpointConfiguration_RepeatedCompactionAndCompletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "configuration.wal")
	storage := configurationCheckpointFixture(t, path)
	t.Cleanup(func() { storage.Close() })
	for _, index := range []uint64{2, 3, 4, 6, 8, 10} {
		require.NoError(t, storage.Compact(remoteSnapshot(index, 1).Data))
		checkConfigurationCheckpoint(t, storage, index)
		require.NoError(t, storage.Close())
		var err error
		storage, err = OpenRaftStorage(path, raftTestConfig())
		require.NoError(t, err)
		checkConfigurationCheckpoint(t, storage, index)
	}
	base := storage.state.baseConfiguration
	old := *base
	// 仅替换未提交完成条目，快照中的联合阶段仍须保留。
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: 10}, Entries: []RaftEntry{{Index: 11, Term: 2}}}))
	require.Equal(t, old, *base)
	require.EqualValues(t, 10, storage.state.configuration.jointIndex)
	require.Zero(t, storage.state.configuration.finalIndex)
	_, _, second := raftConfigurationSequence(t)
	require.ErrorIs(t, storage.Save(RaftUpdate{HardState: storage.state.hard, Entries: []RaftEntry{{Index: 12, Term: 2, Type: RaftEntryConfiguration, Data: second}}}), ErrRaftConfigurationInProgress)
	complete := old.pending.encode()
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: 12}, Entries: []RaftEntry{{Index: 12, Term: 2, Type: RaftEntryConfigurationFinal, Data: complete}}}))
	require.NoError(t, storage.Compact(remoteSnapshot(12, 2).Data))
	require.Empty(t, storage.state.entries)
	require.EqualValues(t, 4, storage.state.configuration.stable.Version)
	require.Zero(t, storage.state.configuration.jointIndex)
	require.NoError(t, storage.Close())
	var err error
	storage, err = OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	require.EqualValues(t, 4, storage.state.configuration.stable.Version)
	_, err = NewRaftNode(storage)
	require.ErrorIs(t, err, ErrRaftConfigurationUnsupported, "全部配置日志被压缩后仍须拒绝固定配置启动")
	before := raftJournalImage(t, storage)
	require.ErrorIs(t, storage.InstallSnapshot(remoteSnapshot(13, 2)), ErrRaftConfigurationUnsupported)
	require.Equal(t, before, raftJournalImage(t, storage))
}

func TestRaftCheckpointConfiguration_Codec(t *testing.T) {
	initial, first, _ := raftConfigurationSequence(t)
	pending, err := decodeRaftConfigurationChange(first)
	require.NoError(t, err)
	joint := &raftConfigurationProgress{stable: initial, pending: pending, jointIndex: 2}
	data := encodeRaftCheckpointConfiguration(joint)
	decoded, err := decodeRaftCheckpointConfiguration(data, initial, 2)
	require.NoError(t, err)
	require.Equal(t, raftConfigurationIdentity(joint.stable), raftConfigurationIdentity(decoded.stable))
	require.Equal(t, joint.pending, decoded.pending)
	require.Equal(t, joint.jointIndex, decoded.jointIndex)
	require.Equal(t, data, encodeRaftCheckpointConfiguration(decoded))
	original := bytes.Clone(data)
	clear(data)
	require.Equal(t, original, encodeRaftCheckpointConfiguration(decoded), "恢复的配置和目标成员不借用检查点负载")
	stable := *joint
	stable.finalIndex = 3
	require.True(t, stable.commit(3))
	data = encodeRaftCheckpointConfiguration(&stable)
	decoded, err = decodeRaftCheckpointConfiguration(data, initial, 3)
	require.NoError(t, err)
	require.Equal(t, &stable, decoded, "本地编号已移除也能恢复稳定配置")
	_, err = decodeRaftCheckpointConfiguration(nil, initial, 3)
	require.NoError(t, err)
	require.Nil(t, encodeRaftCheckpointConfiguration(nil))
	maximum := initial
	maximum.Version, maximum.Voters = 2, make([]uint64, maxRaftMembers)
	for i := range maximum.Voters {
		maximum.Voters[i] = uint64(i + 1)
	}
	record, err := encodeRaftConfigurationChange(maximum, maximum.Voters[:maxRaftMembers-1], maximum.Voters[maxRaftMembers-1:])
	require.NoError(t, err)
	pending, err = decodeRaftConfigurationChange(record)
	require.NoError(t, err)
	data = encodeRaftCheckpointConfiguration(&raftConfigurationProgress{stable: maximum, pending: pending, jointIndex: ^uint64(0)})
	require.Len(t, data, maxRaftBaseCheckpointConfigurationBytes)
	decoded, err = decodeRaftCheckpointConfiguration(data, initial, ^uint64(0))
	require.NoError(t, err)
	require.Equal(t, data, encodeRaftCheckpointConfiguration(decoded))
}

func TestRaftCheckpointConfiguration_SuffixAcrossBatches(t *testing.T) {
	source := configurationCheckpointFixture(t, filepath.Join(t.TempDir(), "source.wal"))
	defer source.Close()
	entries := raftEntries(source)
	entries[2].Data, entries[6].Data = make([]byte, maxRaftEntryBytes), make([]byte, maxRaftEntryBytes)
	storage, path := createRaftStorage(t)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 6}, Entries: entries[:6]}))
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 10}, Entries: entries[6:]}))
	require.NoError(t, storage.Compact(remoteSnapshot(2, 1).Data))
	require.Greater(t, storage.journal.Sequence(), uint64(3), "联合与完成记录分布在多个重写批次中")
	checkConfigurationCheckpoint(t, storage, 2)
	require.NoError(t, storage.Close())
	restored, err := OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	defer restored.Close()
	checkConfigurationCheckpoint(t, restored, 2)
	require.NoError(t, restored.Compact(remoteSnapshot(6, 1).Data))
	checkConfigurationCheckpoint(t, restored, 6)
}

func TestRaftCheckpointConfiguration_Invalid(t *testing.T) {
	initial, first, _ := raftConfigurationSequence(t)
	pending, err := decodeRaftConfigurationChange(first)
	require.NoError(t, err)
	data := encodeRaftCheckpointConfiguration(&raftConfigurationProgress{stable: initial, pending: pending, jointIndex: 2})
	for length := 1; length < len(data); length++ {
		_, err := decodeRaftCheckpointConfiguration(data[:length], initial, 2)
		require.Error(t, err)
	}
	for _, mutate := range []func([]byte) []byte{
		func(b []byte) []byte { b[7]++; return b },
		func(b []byte) []byte { b[8]++; return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[40:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint16(b[48:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint16(b[50:], maxRaftMembers); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[52:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[52:], 3); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint32(b[60:], ^uint32(0)); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[64:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[72:], 1); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[len(b)-8:], 2); return b },
		func(b []byte) []byte { return append(b, 0) },
	} {
		_, err := decodeRaftCheckpointConfiguration(mutate(bytes.Clone(data)), initial, 2)
		require.Error(t, err)
	}
	_, err = decodeRaftCheckpointConfiguration(data, initial, 1)
	require.Error(t, err)
	_, err = decodeRaftCheckpointConfiguration(make([]byte, maxRaftCheckpointConfigurationBytes+1), initial, 2)
	require.Error(t, err)
	// 同一版本必须与初始配置一致，不能借检查点重解释成员角色。
	wrong := initial
	wrong.Voters, wrong.Learners = []uint64{1, 2}, []uint64{3}
	_, err = decodeRaftCheckpointConfiguration(data, wrong, 2)
	require.ErrorIs(t, err, ErrRaftConfigurationConflict)
	_, err = decodeRaftCheckpointConfiguration(encodeRaftCheckpointConfiguration(&raftConfigurationProgress{stable: initial}), initial, 2)
	require.Error(t, err, "初始稳定状态只能使用空元数据，保持规范编码")
}
