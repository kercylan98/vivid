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

func TestRaftNodeConfiguration_DriverRestoresRemovedMember(t *testing.T) {
	for _, compact := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "public.wal")
		storage, node, incoming := prepareKnownConfiguration(t, path, "commit")
		require.NoError(t, incoming.persist())
		_, err := node.advanceIncoming(incoming)
		require.NoError(t, err)
		if compact {
			store := Store{index: node.hard.Commit}
			require.NoError(t, node.Compact(store.Snapshot()))
		}
		require.NoError(t, storage.Close())
		driver, _ := startConfigurationDriver(t, path, knownConfigurationConfig())
		require.NoError(t, driver.err)
		require.EqualValues(t, 3, driver.applied)
		require.EqualValues(t, 2, driver.node.configurationVersion())
		require.True(t, driver.runtimeStatus().Removed)
		driver.close()
		restored, err := OpenRaftStorage(path, knownConfigurationConfig())
		require.NoError(t, err, "驱动完成关闭后释放存储锁")
		require.NoError(t, restored.Close())
	}
}

func knownConfigurationConfig() RaftConfig {
	return RaftConfig{GroupID: "known", NodeID: 1, Voters: []uint64{1, 2, 3}, Learners: []uint64{4, 5}}
}

func prepareKnownConfiguration(t testing.TB, path, stage string) (*RaftStorage, *RaftNode, *raftIncoming) {
	t.Helper()
	storage, err := CreateRaftStorage(path, knownConfigurationConfig())
	require.NoError(t, err)
	hard := RaftHardState{Term: 1, Vote: 1, Commit: 1}
	require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
	data, err := encodeRaftConfigurationChange(storage.config, []uint64{4, 5}, []uint64{2, 3})
	require.NoError(t, err)
	joint := RaftEntry{Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: data}
	final := RaftEntry{Index: 3, Term: 1, Type: RaftEntryConfigurationFinal, Data: data}
	packet := RaftMessage{Cluster: raftGroupToken(storage.config), Type: RaftAppendRequest, From: 2, To: 1, Term: 1, Request: 1, Index: 1, LogTerm: 1, Commit: 1, Entries: []RaftEntry{joint}}
	if stage != "joint" {
		hard.Commit = 2
		require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: []RaftEntry{joint}}))
		packet.Index, packet.Commit, packet.Entries = 2, 2, []RaftEntry{final}
	}
	if stage == "commit" {
		require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: []RaftEntry{final}}))
		packet.Index, packet.Commit, packet.Entries = 3, 3, nil
	}
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	incoming, err := node.prepareIncoming(packet)
	require.NoError(t, err)
	return storage, node, incoming
}

func TestRaftNodeConfiguration_PhasePublication(t *testing.T) {
	for _, stage := range []string{"joint", "final", "commit"} {
		t.Run(stage, func(t *testing.T) {
			storage, node, incoming := prepareKnownConfiguration(t, filepath.Join(t.TempDir(), "phase.wal"), stage)
			defer storage.Close()
			before, hard := node.configuration, node.hard
			require.NoError(t, incoming.persist())
			require.Same(t, before, node.configuration)
			require.Equal(t, hard, node.hard)
			_, err := node.advanceIncoming(incoming)
			require.NoError(t, err)
			if stage == "commit" {
				require.Equal(t, []uint64{4, 5}, node.quorum().incoming)
				require.Empty(t, node.quorum().outgoing)
				status, err := node.Status()
				require.NoError(t, err)
				require.True(t, status.Removed)
			} else {
				if stage == "joint" {
					require.NotEmpty(t, node.quorum().outgoing)
				} else {
					require.Empty(t, node.quorum().outgoing, "完成记录已持久化，选举使用新组")
				}
				require.EqualValues(t, 1, node.configurationVersion())
			}
		})
	}
}

func TestRaftNodeConfiguration_PromotedVoteCheckpoint(t *testing.T) {
	config := knownConfigurationConfig()
	config.NodeID = 4
	path := filepath.Join(t.TempDir(), "promoted.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	defer func() { storage.Close() }()
	data, err := encodeRaftConfigurationChange(storage.config, []uint64{4, 5}, []uint64{1, 2, 3})
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: data}}}))
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 2}, Entries: []RaftEntry{{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: data}}}))
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	require.EqualValues(t, 4, node.hard.Vote, "晋升后的原 Learner 可以持久化自投票")
	packet := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 5, To: 4, Term: 3, Index: 2, LogTerm: 1}
	out, err := node.Step(packet)
	require.NoError(t, err)
	require.False(t, out[0].Reject)
	require.EqualValues(t, 5, node.hard.Vote)
	data, err = encodeRaftConfigurationChange(node.configuration.stable, []uint64{1, 2, 3}, []uint64{4, 5})
	require.NoError(t, err)
	packet.Type, packet.Request, packet.Commit = RaftAppendRequest, 1, 3
	packet.Entries = []RaftEntry{{Index: 3, Term: 3, Type: RaftEntryConfiguration, Data: data}}
	_, err = node.Step(packet)
	require.NoError(t, err)
	packet.Index, packet.LogTerm, packet.Commit = 3, 3, 4
	packet.Entries = []RaftEntry{{Index: 4, Term: 3, Type: RaftEntryConfigurationFinal, Data: data}}
	_, err = node.Step(packet)
	require.NoError(t, err)
	require.EqualValues(t, 5, node.hard.Vote, "角色改变不能清空或改写同任期的历史票")
	store := Store{index: 4}
	require.NoError(t, node.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	require.EqualValues(t, 5, node.hard.Vote)
	_, err = node.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	packet = RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 1, To: 4, Term: 4, Index: 4, LogTerm: 3}
	out, err = node.Step(packet)
	require.NoError(t, err)
	require.False(t, out[0].Reject, "已降级但仍登记的成员可持久化回应，是否计票由候选者配置决定")
	require.EqualValues(t, 1, node.hard.Vote)
}

func TestRaftNodeConfiguration_TransientPromotionVoteCheckpoint(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		config := knownConfigurationConfig()
		config.NodeID = 4
		path := filepath.Join(t.TempDir(), "transient.wal")
		storage, err := CreateRaftStorage(path, config)
		require.NoError(t, err)
		defer func() { storage.Close() }()
		data, err := encodeRaftConfigurationChange(storage.config, []uint64{1, 4, 5}, []uint64{2, 3})
		require.NoError(t, err)
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{
			{Index: 1, Term: 1}, {Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: data},
		}}))
		node, err := NewRaftNode(storage)
		require.NoError(t, err)
		_, err = node.Campaign()
		require.NoError(t, err)
		require.EqualValues(t, 4, node.hard.Vote)
		if rollback {
			packet := RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 2, To: 4, Term: 2, Request: 1, Index: 1, LogTerm: 1,
				Entries: []RaftEntry{{Index: 2, Term: 2}}}
			_, err = node.Step(packet)
			require.NoError(t, err)
			require.Nil(t, node.configuration)
		}
		// 压缩位置尚未包含联合条目，历史票仍可能来自其后的临时晋升。
		store := Store{index: 1}
		memory := &memoryRaftStorage{config: storage.config, state: storage.state}
		require.NoError(t, memory.Compact(store.Snapshot()))
		require.NoError(t, node.Compact(store.Snapshot()))
		require.Equal(t, storage.state.hard, memory.state.hard)
		require.Equal(t, storage.state.configuration, memory.state.configuration)
		require.NoError(t, storage.Close())
		storage, err = OpenRaftStorage(path, config)
		require.NoError(t, err)
		node, err = NewRaftNode(storage)
		require.NoError(t, err)
		require.EqualValues(t, 4, node.hard.Vote)
		require.Equal(t, !rollback, node.quorum().voter(4))
	}
}

func TestRaftNodeConfiguration_ProcessHelper(t *testing.T) {
	path := os.Getenv("VIVID_CORE_CONFIGURATION_CRASH_PATH")
	if path == "" {
		return
	}
	_, _, incoming := prepareKnownConfiguration(t, path, os.Getenv("VIVID_CORE_CONFIGURATION_CRASH_STAGE"))
	require.NoError(t, incoming.persist())
	fmt.Println("ready")
	<-time.After(time.Minute)
	t.Fatal("helper was not terminated")
}

func TestRaftNodeConfiguration_ProcessCrash(t *testing.T) {
	for _, stage := range []string{"joint", "final", "commit"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "crash.wal")
			command := exec.Command(os.Args[0], "-test.run=^TestRaftNodeConfiguration_ProcessHelper$", "-test.timeout=30s")
			command.Env = append(os.Environ(), "VIVID_CORE_CONFIGURATION_CRASH_PATH="+path, "VIVID_CORE_CONFIGURATION_CRASH_STAGE="+stage)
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
			require.NoError(t, command.Process.Kill())
			require.Error(t, command.Wait())
			storage, err := OpenRaftStorage(path, knownConfigurationConfig())
			require.NoError(t, err)
			defer storage.Close()
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			require.Equal(t, RaftFollower, node.role)
			require.EqualValues(t, 1, node.hard.Vote)
			status, err := node.Status()
			require.NoError(t, err)
			require.Equal(t, stage != "commit", status.Joint)
			require.Equal(t, stage == "commit", status.Removed)
			if stage == "joint" {
				require.Equal(t, []uint64{1, 2, 3}, node.quorum().outgoing)
			} else if stage == "final" {
				require.Empty(t, node.quorum().outgoing)
				require.Equal(t, []uint64{4, 5}, node.quorum().incoming)
				require.True(t, node.canCampaign(), "未提交完成记录的旧 voter 可凭新组多数派恢复复制")
			} else {
				require.EqualValues(t, 2, status.ConfigurationVersion)
				require.Empty(t, node.quorum().outgoing)
			}
		})
	}
}
