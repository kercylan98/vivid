package clusterstore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRaftCheckpointConfiguration_InvalidRecoveryIsAtomic(t *testing.T) {
	storage := configurationCheckpointFixture(t, filepath.Join(t.TempDir(), "source.wal"))
	defer storage.Close()
	progress, err := storage.configurationAt(2)
	require.NoError(t, err)
	configuration := encodeRaftCheckpointConfiguration(progress)
	snapshot := remoteSnapshot(2, 1)
	digest := sha256.Sum256(snapshot.Data)
	require.NoError(t, storage.writeSnapshot(snapshot.Data, digest))
	valid := encodeRaftCheckpoint(2, 1, RaftHardState{Term: 1, Commit: 2}, digest, configuration)
	invalid := bytes.Clone(valid)
	binary.LittleEndian.PutUint32(invalid[81:], ^uint32(0))
	badVote := bytes.Clone(valid)
	binary.LittleEndian.PutUint64(badVote[33:], 99)
	badConfiguration := bytes.Clone(configuration)
	badConfiguration[8] ^= 1
	for _, data := range [][]byte{
		invalid, badVote, valid[:len(valid)-1], append(bytes.Clone(valid), 0),
		encodeRaftCheckpoint(2, 1, RaftHardState{Term: 1, Commit: 2}, digest, badConfiguration),
	} {
		before, beforeDigest := storage.state, storage.snapshot
		require.Error(t, storage.restoreCheckpoint(data))
		require.Equal(t, before, storage.state, "校验失败不得发布部分检查点状态")
		require.Equal(t, beforeDigest, storage.snapshot)
		journal, path := createJournal(t)
		_, err := journal.Append(encodeRaftConfig(storage.config))
		require.NoError(t, err)
		_, err = journal.Append(data)
		require.NoError(t, err)
		require.NoError(t, journal.Close())
		image, err := os.ReadFile(path)
		require.NoError(t, err)
		_, err = OpenRaftStorage(path, raftTestConfig())
		require.Error(t, err)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, image, after)
		journal, err = OpenJournal(path, nil)
		require.NoError(t, err, "拒绝恢复后须释放 WAL 锁")
		require.NoError(t, journal.Close())
	}
	// 上一版长度不含配置字段，即使没有配置也不能作为当前检查点解释。
	legacy := bytes.Clone(valid[:81])
	copy(legacy, "VIVIDRF2")
	require.ErrorIs(t, storage.restoreCheckpoint(legacy), ErrInvalidRaftState)
}

func TestRaftCheckpointConfiguration_ProcessHelper(t *testing.T) {
	path := os.Getenv("VIVID_CONFIGURATION_CHECKPOINT_PATH")
	if path == "" {
		return
	}
	storage := configurationCheckpointFixture(t, path)
	index := uint64(2)
	if os.Getenv("VIVID_CONFIGURATION_CHECKPOINT_KIND") == "stable" {
		index = 8
	}
	err := storage.compact(remoteSnapshot(index, 1).Data, func(stage string) error {
		if stage == os.Getenv("VIVID_CONFIGURATION_CHECKPOINT_STAGE") {
			fmt.Println("ready")
			<-time.After(time.Minute)
		}
		return nil
	})
	t.Fatal("helper was not terminated", err)
}

func TestRaftCheckpointConfiguration_ProcessCrash(t *testing.T) {
	for _, kind := range []string{"joint", "stable"} {
		for _, stage := range []string{"snapshot", "candidate", "closed", "published", "installed"} {
			t.Run(kind+"/"+stage, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "crash.wal")
				command := exec.Command(os.Args[0], "-test.run=^TestRaftCheckpointConfiguration_ProcessHelper$", "-test.timeout=30s")
				command.Env = append(os.Environ(), "VIVID_CONFIGURATION_CHECKPOINT_PATH="+path, "VIVID_CONFIGURATION_CHECKPOINT_KIND="+kind, "VIVID_CONFIGURATION_CHECKPOINT_STAGE="+stage)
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
					t.Fatal("helper did not reach configuration checkpoint stage")
				}
				_, err = OpenRaftStorage(path, raftTestConfig())
				require.ErrorIs(t, err, ErrJournalInUse)
				require.NoError(t, command.Process.Kill())
				require.Error(t, command.Wait())
				restored, err := OpenRaftStorage(path, raftTestConfig())
				require.NoError(t, err)
				defer restored.Close()
				if stage == "published" || stage == "installed" {
					index := uint64(2)
					if kind == "stable" {
						index = 8
					}
					checkConfigurationCheckpoint(t, restored, index)
				} else {
					require.Zero(t, restored.state.baseIndex)
					require.Nil(t, restored.state.baseConfiguration)
					require.EqualValues(t, 3, restored.state.configuration.stable.Version)
					require.EqualValues(t, 10, restored.state.configuration.jointIndex)
					require.EqualValues(t, 11, restored.state.configuration.finalIndex)
				}
				require.NoError(t, restored.Reclaim())
				_, err = NewRaftNode(restored)
				require.ErrorIs(t, err, ErrRaftConfigurationUnsupported)
			})
		}
	}
}

func FuzzRaftCheckpointConfiguration_Decode(f *testing.F) {
	initial, first, _ := raftConfigurationSequence(f)
	pending, err := decodeRaftConfigurationChange(first)
	require.NoError(f, err)
	progress := raftConfigurationProgress{stable: initial, pending: pending, jointIndex: 2}
	f.Add(encodeRaftCheckpointConfiguration(&progress))
	progress.finalIndex = 3
	progress.commit(3)
	f.Add(encodeRaftCheckpointConfiguration(&progress))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		decoded, err := decodeRaftCheckpointConfiguration(data, initial, 10)
		if err != nil {
			return
		}
		require.True(t, bytes.Equal(data, encodeRaftCheckpointConfiguration(decoded)))
		if decoded != nil {
			require.True(t, validRaftMembers(decoded.stable.Voters, decoded.stable.Learners))
			require.GreaterOrEqual(t, decoded.stable.Version, initial.Version)
			require.LessOrEqual(t, decoded.jointIndex, uint64(10))
			require.Zero(t, decoded.finalIndex)
		}
	})
}
