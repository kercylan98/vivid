package clusterstore

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func raftConfigurationSequence(t testing.TB) (RaftConfig, []byte, []byte) {
	t.Helper()
	initial, err := normalizeRaftConfig(raftTestConfig())
	require.NoError(t, err)
	first, err := encodeRaftConfigurationChange(initial, []uint64{2, 3}, []uint64{4})
	require.NoError(t, err)
	next := RaftConfig{GroupID: initial.GroupID, NodeID: 2, Version: 2, Voters: []uint64{2, 3}, Learners: []uint64{4}}
	second, err := encodeRaftConfigurationChange(next, []uint64{2, 3, 4}, nil)
	require.NoError(t, err)
	return initial, first, second
}

func TestRaftConfigurationProgress_StagesAndRecovery(t *testing.T) {
	initial, first, second := raftConfigurationSequence(t)
	storage, path := createRaftStorage(t)
	t.Cleanup(func() { storage.Close() })
	stages := []struct {
		commit, version, joint, final uint64
		entries                       []RaftEntry
	}{
		{1, 1, 2, 0, []RaftEntry{{Index: 1, Term: 1}, {Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: first}}},
		{2, 1, 2, 0, nil}, // 联合记录提交仍不能接纳下一次变更。
		{2, 1, 2, 4, []RaftEntry{{Index: 3, Term: 1, Data: []byte("ordinary")}, {Index: 4, Term: 1, Type: RaftEntryConfigurationFinal, Data: first}}},
		{4, 2, 0, 0, nil},
		{4, 2, 5, 0, []RaftEntry{{Index: 5, Term: 1, Type: RaftEntryConfiguration, Data: second}}},
		{5, 2, 5, 6, []RaftEntry{{Index: 6, Term: 1, Type: RaftEntryConfigurationFinal, Data: second}}},
		{6, 3, 0, 0, nil},
	}
	for _, stage := range stages {
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: stage.commit}, Entries: stage.entries}))
		progress := *storage.state.configuration
		require.Equal(t, stage.version, progress.stable.Version)
		require.Equal(t, stage.joint, progress.jointIndex)
		require.Equal(t, stage.final, progress.finalIndex)
		require.Equal(t, initial, storage.Configuration(), "日志顺序校验不激活运行时配置")
		if stage.commit == 1 {
			require.NoError(t, storage.Compact(remoteSnapshot(1, 1).Data))
		}
		require.NoError(t, storage.Close())
		var err error
		storage, err = OpenRaftStorage(path, initial)
		require.NoError(t, err)
		require.Equal(t, progress, *storage.state.configuration, "每个阶段均能从 WAL 重建，含本地节点已被移除的后续版本")
		_, err = NewRaftNode(storage)
		require.ErrorIs(t, err, ErrRaftConfigurationUnsupported)
		if stage.commit >= 2 {
			require.ErrorIs(t, storage.Compact(remoteSnapshot(2, 1).Data), ErrRaftConfigurationUnsupported)
		}
	}
	require.NoError(t, storage.Close())
}

func TestRaftConfigurationProgress_BatchCatchUp(t *testing.T) {
	_, first, second := raftConfigurationSequence(t)
	entries := []RaftEntry{
		{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: first},
		{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: first},
		{Index: 3, Term: 2, Type: RaftEntryConfiguration, Data: second},
		{Index: 4, Term: 2, Type: RaftEntryConfigurationFinal, Data: second},
	}
	for _, commit := range []uint64{3, 4} {
		storage, path := createRaftStorage(t)
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: commit}, Entries: entries}))
		progress := storage.state.configuration
		require.NotNil(t, progress)
		if commit == 3 {
			require.EqualValues(t, 2, progress.stable.Version)
			require.EqualValues(t, 3, progress.jointIndex)
			require.EqualValues(t, 4, progress.finalIndex)
		} else {
			require.EqualValues(t, 3, progress.stable.Version)
			require.Zero(t, progress.jointIndex)
		}
		sequence := storage.journal.Sequence()
		// 匹配片段不能截断后续完成记录或重复占用在途位置。
		require.NoError(t, storage.Save(RaftUpdate{HardState: storage.state.hard, Entries: entries[:1]}))
		require.Same(t, progress, storage.state.configuration)
		require.Equal(t, sequence, storage.journal.Sequence())
		require.NoError(t, storage.Close())
		restored, err := OpenRaftStorage(path, raftTestConfig())
		require.NoError(t, err)
		require.Equal(t, progress, restored.state.configuration)
		require.NoError(t, restored.Close())
	}
}

func TestRaftConfigurationProgress_InvalidSequences(t *testing.T) {
	initial, first, second := raftConfigurationSequence(t)
	other, err := encodeRaftConfigurationChange(initial, []uint64{1, 2, 3}, []uint64{5})
	require.NoError(t, err)
	wrongGroup := bytes.Clone(first)
	wrongGroup[8] ^= 1
	joint := RaftEntry{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: first}
	final := RaftEntry{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: first}
	for _, tc := range []struct {
		name    string
		commit  uint64
		entries []RaftEntry
		want    error
	}{
		{"final without joint", 0, []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfigurationFinal, Data: first}}, ErrRaftConfigurationConflict},
		{"overlapping changes", 1, []RaftEntry{joint, {Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: second}}, ErrRaftConfigurationInProgress},
		{"duplicate joint", 1, []RaftEntry{joint, {Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: first}}, ErrRaftConfigurationInProgress},
		{"uncommitted joint", 0, []RaftEntry{joint, final}, ErrRaftConfigurationConflict},
		{"different completion", 1, []RaftEntry{joint, {Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: other}}, ErrRaftConfigurationConflict},
		{"duplicate completion", 1, []RaftEntry{joint, final, {Index: 3, Term: 1, Type: RaftEntryConfigurationFinal, Data: first}}, ErrRaftConfigurationConflict},
		{"uncommitted completion", 1, []RaftEntry{joint, final, {Index: 3, Term: 1, Type: RaftEntryConfiguration, Data: second}}, ErrRaftConfigurationInProgress},
		{"stale next version", 2, []RaftEntry{joint, final, {Index: 3, Term: 1, Type: RaftEntryConfiguration, Data: first}}, ErrRaftConfigurationConflict},
		{"skipped version", 0, []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: second}}, ErrRaftConfigurationConflict},
		{"wrong group", 0, []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: wrongGroup}}, ErrRaftIdentity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage, path := createRaftStorage(t)
			before := raftJournalImage(t, storage)
			update := RaftUpdate{HardState: RaftHardState{Term: 1, Commit: tc.commit}, Entries: tc.entries}
			require.ErrorIs(t, storage.Save(update), tc.want)
			require.Nil(t, storage.state.configuration)
			require.Empty(t, storage.state.entries)
			require.Zero(t, storage.state.hard.Term)
			require.Equal(t, before, raftJournalImage(t, storage), "无效批次不得部分发布前面的合法配置")
			// 完整但语义无效的 WAL 批次也必须拒绝，不能只校验各条正文格式。
			_, err := storage.journal.Append(encodeRaftUpdate(update))
			require.NoError(t, err)
			require.NoError(t, storage.Close())
			image, err := os.ReadFile(path)
			require.NoError(t, err)
			_, err = OpenRaftStorage(path, initial)
			require.ErrorIs(t, err, ErrInvalidRaftState)
			require.ErrorIs(t, err, tc.want)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, image, after)
			journal, err := OpenJournal(path, nil)
			require.NoError(t, err, "恢复失败须释放文件锁")
			require.NoError(t, journal.Close())
		})
	}
}

func TestRaftConfigurationProgress_ConflictReplacement(t *testing.T) {
	initial, first, second := raftConfigurationSequence(t)
	for _, committedJoint := range []bool{false, true} {
		storage, path := createRaftStorage(t)
		commit := uint64(0)
		if committedJoint {
			commit = 1
		}
		entries := []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: first}}
		if committedJoint {
			entries = append(entries, RaftEntry{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: first})
		}
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: commit}, Entries: entries}))
		old := storage.state.configuration
		oldValue := *old
		index := commit + 1
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: commit}, Entries: []RaftEntry{{Index: index, Term: 2}}}))
		require.Equal(t, oldValue, *old, "后缀替换不得修改已发布的进度对象")
		if committedJoint {
			require.EqualValues(t, 1, storage.state.configuration.jointIndex)
			require.Zero(t, storage.state.configuration.finalIndex)
			require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: 3}, Entries: []RaftEntry{{Index: 3, Term: 2, Type: RaftEntryConfigurationFinal, Data: first}}}))
		} else {
			require.Nil(t, storage.state.configuration, "撤销未提交联合条目后解除预留")
			require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: 3}, Entries: []RaftEntry{
				{Index: 2, Term: 2, Type: RaftEntryConfiguration, Data: first}, {Index: 3, Term: 2, Type: RaftEntryConfigurationFinal, Data: first},
			}}))
		}
		require.EqualValues(t, 2, storage.state.configuration.stable.Version)
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: 3}, Entries: []RaftEntry{{Index: 4, Term: 2, Type: RaftEntryConfiguration, Data: second}}}))
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 3, Commit: 3}, Entries: []RaftEntry{{Index: 4, Term: 3}}}))
		require.EqualValues(t, 2, storage.state.configuration.stable.Version, "下一次未提交变更被替换不能回退已完成版本")
		require.Zero(t, storage.state.configuration.jointIndex)
		require.ErrorIs(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 4, Commit: 3}, Entries: []RaftEntry{{Index: 3, Term: 4}}}), ErrInvalidRaftUpdate)
		require.NoError(t, storage.Close())
		restored, err := OpenRaftStorage(path, initial)
		require.NoError(t, err)
		require.EqualValues(t, 2, restored.state.configuration.stable.Version)
		require.Zero(t, restored.state.configuration.jointIndex)
		require.NoError(t, restored.Close())
	}
}

func TestRaftConfigurationProgress_PersistenceBoundary(t *testing.T) {
	_, first, _ := raftConfigurationSequence(t)
	for _, stage := range []string{"joint", "final", "commit"} {
		for _, failure := range []bool{false, true} {
			storage, path := createRaftStorage(t)
			update := RaftUpdate{HardState: RaftHardState{Term: 1}, Entries: []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: bytes.Clone(first)}}}
			if stage != "joint" {
				update.HardState.Commit = 1
				require.NoError(t, storage.Save(update))
				update.Entries = []RaftEntry{{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: bytes.Clone(first)}}
			}
			if stage == "commit" {
				require.NoError(t, storage.Save(update))
				update.Entries, update.HardState.Commit = nil, 2
			}
			before := storage.state.configuration
			expected, err := storage.prepare(update)
			require.NoError(t, err)
			if failure {
				storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
			}
			write, err := storage.prepareSave(update)
			require.NoError(t, err)
			require.Same(t, before, storage.state.configuration)
			for _, entry := range update.Entries {
				clear(entry.Data)
			}
			if failure {
				require.ErrorIs(t, write.persist(), io.ErrUnexpectedEOF)
				require.Same(t, before, storage.state.configuration)
				require.ErrorIs(t, storage.advanceSave(write), io.ErrUnexpectedEOF)
				require.Same(t, before, storage.state.configuration)
				require.ErrorIs(t, storage.Save(RaftUpdate{}), ErrJournalFailed)
			} else {
				require.NoError(t, write.persist())
				require.Same(t, before, storage.state.configuration, "刷盘完成仍须等待 advance 才发布配置进度")
				require.NoError(t, storage.advanceSave(write))
				require.Equal(t, expected.configuration, storage.state.configuration)
			}
			require.Nil(t, write.change.configuration, "释放完成对象不能继续保留成员列表")
			require.NoError(t, storage.Close())
			restored, err := OpenRaftStorage(path, raftTestConfig())
			require.NoError(t, err)
			require.Equal(t, expected.configuration, restored.state.configuration, "Sync 返回错误时完整批次仍可能在恢复后存在")
			require.NoError(t, restored.Close())
		}
	}
}
