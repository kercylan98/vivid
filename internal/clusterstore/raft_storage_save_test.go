package clusterstore

import (
	"io"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func waitStorageSave(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("持久化执行者没有退出")
	}
}

func TestRaftStorageSave_PublishAfterPersistence(t *testing.T) {
	for _, index := range []uint64{2, 4} {
		name := "replace"
		if index == 4 {
			name = "append"
		}
		t.Run(name, func(t *testing.T) {
			storage, path := createRaftStorage(t)
			before := RaftHardState{Term: 2, Vote: 1, Commit: 1}
			require.NoError(t, storage.Save(RaftUpdate{HardState: before, Entries: []RaftEntry{
				{Index: 1, Term: 1, Data: []byte("committed")},
				{Index: 2, Term: 2, Data: []byte("old")},
				{Index: 3, Term: 2, Data: []byte("suffix")},
			}}))
			entries := raftEntries(storage)
			gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
			storage.journal.file = gate
			update := RaftUpdate{HardState: RaftHardState{Term: 3, Vote: 2, Commit: index}, Entries: []RaftEntry{{Index: index, Term: 3, Data: []byte("replacement")}}}
			hard := update.HardState
			write, err := storage.prepareSave(update)
			require.NoError(t, err)
			require.ErrorIs(t, storage.advanceSave(write), ErrRaftStorageBusy)
			require.ErrorIs(t, new(RaftStorage).advanceSave(write), ErrInvalidRaftUpdate)
			// 准备结束即冻结输入，内存变更与磁盘批次不能分别引用可变的调用方字节。
			update.HardState.Term = 99
			update.Entries[0].Index = 99
			update.Entries[0].Term = 99
			clear(update.Entries[0].Data)
			done := make(chan struct{})
			var resume sync.Once
			t.Cleanup(func() {
				resume.Do(func() { close(gate.resume) })
				waitStorageSave(t, done)
			})
			var persistErr error
			go func() {
				defer close(done)
				persistErr = write.persist()
			}()
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("没有进入真实 WAL Sync")
			}
			for range 20 {
				actual, err := storage.State()
				require.NoError(t, err)
				require.Equal(t, before, actual)
				last, err := storage.LastIndex()
				require.NoError(t, err)
				require.EqualValues(t, 3, last)
				term, err := storage.Term(2)
				require.NoError(t, err)
				require.EqualValues(t, 2, term)
				entry, err := storage.Entry(3)
				require.NoError(t, err)
				require.Equal(t, entries[2], entry)
			}
			require.ErrorIs(t, write.persist(), ErrInvalidRaftUpdate, "同一准备不能启动第二个执行者")
			require.ErrorIs(t, storage.advanceSave(write), ErrRaftStorageBusy)
			require.ErrorIs(t, storage.Save(RaftUpdate{HardState: before}), ErrRaftStorageBusy)
			require.ErrorIs(t, storage.Compact(nil), ErrRaftStorageBusy)
			require.ErrorIs(t, storage.InstallSnapshot(remoteSnapshot(8, 3)), ErrRaftStorageBusy)
			require.ErrorIs(t, storage.Reclaim(), ErrRaftStorageBusy)
			require.ErrorIs(t, storage.Close(), ErrRaftStorageBusy)
			_, err = OpenRaftStorage(path, raftTestConfig())
			require.ErrorIs(t, err, ErrJournalInUse, "I/O 结束前不能释放节点目录锁")
			resume.Do(func() { close(gate.resume) })
			waitStorageSave(t, done)
			require.NoError(t, persistErr)
			require.EqualValues(t, 1, gate.count.Load())
			actual, err := storage.State()
			require.NoError(t, err)
			require.Equal(t, before, actual, "刷盘返回不自动发布新状态")
			require.Equal(t, entries, raftEntries(storage), "冲突替换与扩容都不能提前修改已发布日志")
			require.NoError(t, storage.advanceSave(write))
			require.Equal(t, hard, storage.state.hard)
			require.Equal(t, index, storage.state.lastIndex())
			entry, err := storage.Entry(index)
			require.NoError(t, err)
			require.Equal(t, RaftEntry{Index: index, Term: 3, Data: []byte("replacement")}, entry)
			require.Nil(t, write.journal)
			require.Nil(t, write.payload)
			require.Nil(t, write.change.reserved, "旧完成对象不能继续保留整份日志")
			// 旧完成不能发布下一次准备；重复发布也不能再次更新存储。
			next, err := storage.prepareSave(RaftUpdate{HardState: RaftHardState{Term: 4, Vote: 3, Commit: index}})
			require.NoError(t, err)
			require.ErrorIs(t, storage.advanceSave(write), ErrInvalidRaftUpdate)
			require.Same(t, next, storage.pending)
			require.NoError(t, next.persist())
			require.NoError(t, storage.advanceSave(next))
			require.ErrorIs(t, storage.advanceSave(next), ErrInvalidRaftUpdate)
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, raftTestConfig())
			require.NoError(t, err)
			defer recovered.Close()
			require.Equal(t, RaftHardState{Term: 4, Vote: 3, Commit: index}, recovered.state.hard)
			entry, err = recovered.Entry(index)
			require.NoError(t, err)
			require.Equal(t, []byte("replacement"), entry.Data)
		})
	}
}

func TestRaftStorageSave_SnapshotView(t *testing.T) {
	storage, snapshots := checkpointFixture(t, filepath.Join(t.TempDir(), "snapshot.wal"))
	defer storage.Close()
	require.NoError(t, storage.Compact(snapshots[2]))
	before, err := storage.Snapshot()
	require.NoError(t, err)
	metadata, err := storage.SnapshotMetadata()
	require.NoError(t, err)
	write, err := storage.prepareSave(RaftUpdate{HardState: RaftHardState{Term: 3, Vote: 2, Commit: 4}, Entries: []RaftEntry{{Index: 4, Term: 3, Data: []byte("new")}}})
	require.NoError(t, err)
	for _, persisted := range []bool{false, true} {
		if persisted {
			require.NoError(t, write.persist())
		}
		snapshot, err := storage.Snapshot()
		require.NoError(t, err)
		require.Equal(t, before, snapshot)
		actual, err := storage.SnapshotMetadata()
		require.NoError(t, err)
		require.Equal(t, metadata, actual)
		base, term, err := storage.LogBase()
		require.NoError(t, err)
		require.EqualValues(t, 2, base)
		require.EqualValues(t, 1, term)
	}
	require.NoError(t, storage.advanceSave(write))
	require.NoError(t, storage.Compact(snapshots[4]))
}

type interruptedSaveFile struct {
	journalFile
	mode string
}

func (f interruptedSaveFile) Sync() error {
	if f.mode == "panic" {
		panic("sync panic")
	}
	runtime.Goexit()
	return nil
}

func TestRaftStorageSave_FailureHandoff(t *testing.T) {
	for _, mode := range []string{"short", "sync", "panic", "goexit"} {
		t.Run(mode, func(t *testing.T) {
			storage, path := createRaftStorage(t)
			before := RaftHardState{Term: 1, Vote: 1, Commit: 1}
			require.NoError(t, storage.Save(RaftUpdate{HardState: before, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
			if mode == "short" || mode == "sync" {
				file := &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
				if mode == "short" {
					file.syncErr, file.writeLimit = nil, journalRecordHeader+1
				}
				storage.journal.file = file
			} else {
				storage.journal.file = interruptedSaveFile{journalFile: storage.journal.file, mode: mode}
			}
			hard := RaftHardState{Term: 2, Vote: 2, Commit: 2}
			write, err := storage.prepareSave(RaftUpdate{HardState: hard, Entries: []RaftEntry{{Index: 2, Term: 2, Data: []byte("unknown")}}})
			require.NoError(t, err)
			done := make(chan struct{})
			go func() {
				defer close(done)
				write.persist()
			}()
			waitStorageSave(t, done)
			actual, err := storage.State()
			require.NoError(t, err)
			require.Equal(t, before, actual, "失败完成被接纳前仍只读取最后发布状态")
			err = storage.advanceSave(write)
			require.Error(t, err)
			if mode == "short" {
				require.ErrorIs(t, err, io.ErrShortWrite)
			} else if mode == "sync" {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			}
			require.Equal(t, before, storage.state.hard)
			_, err = storage.State()
			require.ErrorIs(t, err, ErrJournalFailed)
			require.ErrorIs(t, storage.Save(RaftUpdate{HardState: hard}), ErrJournalFailed)
			require.Nil(t, write.journal)
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, raftTestConfig())
			require.NoError(t, err)
			defer recovered.Close()
			want := hard
			if mode == "short" {
				want = before
			}
			require.Equal(t, want, recovered.state.hard, "未确认的完整记录仍可能在恢复后提交")
		})
	}
}

func TestRaftStorageSave_ClosePreparedOrCompleted(t *testing.T) {
	for _, persisted := range []bool{false, true} {
		storage, path := createRaftStorage(t)
		write, err := storage.prepareSave(RaftUpdate{HardState: RaftHardState{Term: 1, Vote: 1}})
		require.NoError(t, err)
		if persisted {
			require.NoError(t, write.persist())
		}
		require.NoError(t, storage.Close())
		require.ErrorIs(t, write.persist(), ErrInvalidRaftUpdate)
		require.ErrorIs(t, storage.advanceSave(write), ErrInvalidRaftUpdate)
		require.Nil(t, write.journal)
		require.Nil(t, write.change.reserved)
		recovered, err := OpenRaftStorage(path, raftTestConfig())
		require.NoError(t, err)
		want := RaftHardState{}
		if persisted {
			want = RaftHardState{Term: 1, Vote: 1}
		}
		require.Equal(t, want, recovered.state.hard)
		require.NoError(t, recovered.Close())
	}
}

func TestRaftStorageSave_CapacityAndNoop(t *testing.T) {
	storage, _ := createRaftStorage(t)
	write, err := storage.prepareSave(RaftUpdate{})
	require.NoError(t, err)
	require.Nil(t, write)
	write, err = storage.prepareSave(RaftUpdate{HardState: RaftHardState{Vote: 1}})
	require.ErrorIs(t, err, ErrInvalidRaftUpdate)
	require.Nil(t, write)
	require.Nil(t, storage.pending)
	offset := storage.journal.offset
	storage.journal.offset = maxJournalBytes
	write, err = storage.prepareSave(RaftUpdate{HardState: RaftHardState{Term: 1, Vote: 1}})
	require.NoError(t, err)
	require.ErrorIs(t, write.persist(), ErrJournalCapacity)
	require.ErrorIs(t, storage.advanceSave(write), ErrJournalCapacity)
	hard, err := storage.State()
	require.NoError(t, err, "容量预检拒绝不使存储进入 I/O 失败状态")
	require.Zero(t, hard)
	storage.journal.offset = offset
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Vote: 1}}))
}
