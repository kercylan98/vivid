package clusterstore

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRaftSnapshotConfiguration_ProcessHelper(t *testing.T) {
	path := os.Getenv("VIVID_CONFIGURATION_INSTALL_PATH")
	if path == "" {
		return
	}
	source := configurationCheckpointFixture(t, path+".source")
	defer source.Close()
	storage, err := CreateRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Vote: 2, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
	index := uint64(2)
	if os.Getenv("VIVID_CONFIGURATION_INSTALL_KIND") == "stable" {
		index = 8
	}
	err = storage.installSnapshot(configurationSnapshot(t, source, index, 1), func(stage string) error {
		if stage == os.Getenv("VIVID_CONFIGURATION_INSTALL_STAGE") {
			fmt.Println("ready")
			<-time.After(time.Minute)
		}
		return nil
	})
	t.Fatal("helper was not terminated", err)
}

func TestRaftSnapshotConfiguration_ProcessCrash(t *testing.T) {
	for _, kind := range []string{"joint", "stable"} {
		for _, stage := range []string{"snapshot", "candidate", "closed", "published", "installed"} {
			t.Run(kind+"/"+stage, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "target.wal")
				command := exec.Command(os.Args[0], "-test.run=^TestRaftSnapshotConfiguration_ProcessHelper$", "-test.timeout=30s")
				command.Env = append(os.Environ(), "VIVID_CONFIGURATION_INSTALL_PATH="+path, "VIVID_CONFIGURATION_INSTALL_KIND="+kind, "VIVID_CONFIGURATION_INSTALL_STAGE="+stage)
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
					t.Fatal("helper did not reach snapshot installation stage")
				}
				_, err = OpenRaftStorage(path, raftTestConfig())
				require.ErrorIs(t, err, ErrJournalInUse)
				require.NoError(t, command.Process.Kill())
				require.Error(t, command.Wait())
				storage, err := OpenRaftStorage(path, raftTestConfig())
				require.NoError(t, err)
				defer storage.Close()
				require.EqualValues(t, 2, storage.state.hard.Term)
				require.EqualValues(t, 2, storage.state.hard.Vote)
				if stage == "published" || stage == "installed" {
					index, version, joint := uint64(2), uint64(1), uint64(2)
					if kind == "stable" {
						index, version, joint = 8, 3, 0
					}
					require.Equal(t, index, storage.state.baseIndex)
					require.Equal(t, index, storage.state.hard.Commit)
					require.Equal(t, version, storage.state.configuration.stable.Version)
					require.Equal(t, joint, storage.state.configuration.jointIndex)
					snapshot, err := storage.Snapshot()
					require.NoError(t, err)
					require.NoError(t, validateRaftSnapshot(snapshot))
					_, err = NewRaftNode(storage)
					require.ErrorIs(t, err, ErrRaftConfigurationUnsupported)
				} else {
					require.Zero(t, storage.state.baseIndex)
					require.EqualValues(t, 1, storage.state.hard.Commit)
					require.Nil(t, storage.state.configuration)
				}
				require.NoError(t, storage.Reclaim())
			})
		}
	}
}
