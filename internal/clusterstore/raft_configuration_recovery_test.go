package clusterstore

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRaftConfigurationProgress_CanceledPreparationAndCapacity(t *testing.T) {
	_, first, _ := raftConfigurationSequence(t)
	storage, path := createRaftStorage(t)
	update := RaftUpdate{HardState: RaftHardState{Term: 1}, Entries: []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: first}}}
	offset := storage.journal.offset
	storage.journal.offset = maxJournalBytes
	require.ErrorIs(t, storage.Save(update), ErrJournalCapacity)
	require.Nil(t, storage.state.configuration, "容量拒绝不得占用在途变更名额")
	storage.journal.offset = offset
	write, err := storage.prepareSave(update)
	require.NoError(t, err)
	require.NotNil(t, write.change.configuration)
	require.NoError(t, storage.Close())
	require.Nil(t, write.change.configuration)
	require.ErrorIs(t, write.persist(), ErrInvalidRaftUpdate)
	restored, err := OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	defer restored.Close()
	require.Nil(t, restored.state.configuration)
	require.NoError(t, restored.Save(update), "准备未写出时关闭，恢复后仍可接纳原变更")
}

func TestRaftConfigurationProgress_SnapshotSuffix(t *testing.T) {
	initial, first, _ := raftConfigurationSequence(t)
	for _, match := range []bool{false, true} {
		storage, _ := createRaftStorage(t)
		memory := &memoryRaftStorage{config: initial}
		update := RaftUpdate{HardState: RaftHardState{Term: 3, Commit: 1}, Entries: []RaftEntry{
			{Index: 1, Term: 1}, {Index: 2, Term: 2}, {Index: 3, Term: 2, Type: RaftEntryConfiguration, Data: first},
		}}
		require.NoError(t, storage.Save(update))
		require.NoError(t, memory.Save(update))
		term := uint64(1)
		if match {
			term = 2
		}
		snapshot := remoteSnapshot(2, term)
		require.NoError(t, storage.InstallSnapshot(snapshot))
		require.NoError(t, memory.InstallSnapshot(snapshot))
		require.Equal(t, storage.state.configuration, memory.state.configuration, "内存副本与真实恢复须一致保留或丢弃未提交配置后缀")
		if match {
			require.EqualValues(t, 3, storage.state.configuration.jointIndex)
		} else {
			require.Nil(t, storage.state.configuration)
			require.NoError(t, storage.Save(RaftUpdate{HardState: storage.state.hard, Entries: []RaftEntry{{Index: 3, Term: 3, Type: RaftEntryConfiguration, Data: first}}}))
		}
	}
}

func TestRaftConfigurationProgress_IncompleteCompletion(t *testing.T) {
	_, first, _ := raftConfigurationSequence(t)
	storage, path := createRaftStorage(t)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: first}}}))
	before := *storage.state.configuration
	storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, writeLimit: journalRecordHeader + 1}
	update := RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 2}, Entries: []RaftEntry{{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: first}}}
	require.ErrorIs(t, storage.Save(update), io.ErrShortWrite)
	require.Equal(t, before, *storage.state.configuration)
	require.NoError(t, storage.Close())
	restored, err := OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	defer restored.Close()
	require.Equal(t, before, *restored.state.configuration, "未写完整的完成批次不能提前解除联合状态")
	require.Positive(t, restored.RecoveredTailBytes())
	require.NoError(t, restored.Save(update))
	require.EqualValues(t, 2, restored.state.configuration.stable.Version)
}

func TestRaftConfigurationProgress_ProcessHelper(t *testing.T) {
	path := os.Getenv("VIVID_CONFIGURATION_CRASH_PATH")
	if path == "" {
		return
	}
	_, first, _ := raftConfigurationSequence(t)
	storage, err := CreateRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	stage := os.Getenv("VIVID_CONFIGURATION_CRASH_STAGE")
	update := RaftUpdate{HardState: RaftHardState{Term: 1}, Entries: []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: first}}}
	if stage != "joint" {
		update.HardState.Commit = 1
		require.NoError(t, storage.Save(update))
		update.Entries = []RaftEntry{{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: first}}
	}
	if stage == "commit" {
		require.NoError(t, storage.Save(update))
		update.Entries, update.HardState.Commit = nil, 2
	}
	write, err := storage.prepareSave(update)
	require.NoError(t, err)
	require.NoError(t, write.persist())
	// 故意停在真实刷盘成功、尚未向存储所有者交接的位置，不执行 Close。
	fmt.Println("ready")
	<-time.After(time.Minute)
	t.Fatal("helper was not terminated")
}

func TestRaftConfigurationProgress_ProcessCrash(t *testing.T) {
	for _, stage := range []string{"joint", "final", "commit"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "crash.wal")
			command := exec.Command(os.Args[0], "-test.run=^TestRaftConfigurationProgress_ProcessHelper$", "-test.timeout=30s")
			command.Env = append(os.Environ(), "VIVID_CONFIGURATION_CRASH_PATH="+path, "VIVID_CONFIGURATION_CRASH_STAGE="+stage)
			stdout, err := command.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, command.Start())
			t.Cleanup(func() {
				if command.ProcessState == nil {
					command.Process.Kill()
					command.Wait()
				}
			})
			ready := make(chan string, 1)
			go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); ready <- line }()
			select {
			case line := <-ready:
				require.Equal(t, "ready\n", line)
			case <-time.After(10 * time.Second):
				t.Fatal("helper did not persist configuration")
			}
			_, err = OpenRaftStorage(path, raftTestConfig())
			require.ErrorIs(t, err, ErrJournalInUse)
			require.NoError(t, command.Process.Kill())
			require.Error(t, command.Wait())
			restored, err := OpenRaftStorage(path, raftTestConfig())
			require.NoError(t, err)
			defer restored.Close()
			progress := restored.state.configuration
			require.NotNil(t, progress)
			if stage == "commit" {
				require.EqualValues(t, 2, progress.stable.Version)
				require.Zero(t, progress.jointIndex)
			} else {
				require.EqualValues(t, 1, progress.stable.Version)
				require.EqualValues(t, 1, progress.jointIndex)
				if stage == "final" {
					require.EqualValues(t, 2, progress.finalIndex)
				} else {
					require.Zero(t, progress.finalIndex)
				}
			}
			_, err = NewRaftNode(restored)
			require.ErrorIs(t, err, ErrRaftConfigurationUnsupported)
		})
	}
}
