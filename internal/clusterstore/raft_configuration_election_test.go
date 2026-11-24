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

func TestRaftConfigurationElection_UnpropagatedPromotion(t *testing.T) {
	for _, candidate := range []uint64{2, 4} {
		for _, target := range [][]uint64{{1, 4, 5}, {4, 5}} {
			t.Run(fmt.Sprintf("candidate=%d/voters=%v", candidate, target), func(t *testing.T) {
				network := knownConfigurationNetwork(t)
				leader := network.nodes[1]
				_, out, err := leader.proposeConfiguration(target, []uint64{2, 3})
				require.NoError(t, err)
				// 仅发送给部分节点，保留仍以旧角色观察候选者或自身的副本。
				for _, message := range out {
					if candidate == 2 && (message.To == 2 || message.To == 3) || candidate == 4 && message.To == 4 {
						network.queue = append(network.queue, message)
					}
				}
				// 单次送达并丢弃其后的应答，联合记录不能提前提交或继续扩散。
				for len(network.queue) > 0 {
					message := network.queue[0]
					network.queue = network.queue[1:]
					_, err := network.nodes[message.To].Step(message)
					require.NoError(t, err)
				}
				require.EqualValues(t, 1, leader.hard.Commit)
				for id := uint64(1); id <= 5; id++ {
					network.nodes[id], err = newRaftNode(network.disks[id])
					require.NoError(t, err)
				}
				network.blocked[1] = true // 原 Leader 永久失去联系，恢复不能依赖其继续复制。
				require.Nil(t, network.nodes[5].configuration)
				network.campaign(t, candidate)
				drainConfigurationNetwork(t, network)
				leader = network.nodes[candidate]
				require.Equal(t, RaftLeader, leader.role)
				require.NotNil(t, leader.configuration)
				require.GreaterOrEqual(t, leader.hard.Commit, leader.configuration.jointIndex)
				for _, id := range []uint64{2, 3, 4, 5} {
					require.True(t, network.nodes[id].quorum().voter(4), "新 Leader 补齐配置后才改变本地计票集合")
				}
				// 原 Leader 仍不可达时完成两阶段，旧组由 2/3 构成多数派。
				_, out, err = leader.completeConfiguration()
				require.NoError(t, err)
				network.queue = out
				drainConfigurationNetwork(t, network)
				leader = recoverConfigurationElection(t, network)
				index, out, err := leader.Propose([]byte("recovered"))
				require.NoError(t, err)
				network.queue = out
				drainConfigurationNetwork(t, network)
				for _, id := range leader.members {
					require.Equal(t, index, network.nodes[id].hard.Commit)
					require.Equal(t, target, network.nodes[id].quorum().incoming)
					require.Empty(t, network.nodes[id].quorum().outgoing)
				}
			})
		}
	}
}

// recoverConfigurationElection 在故障停止后让日志最新且本地具竞选资格的成员重试。
// 不为尚未保存晋升的成员伪造配置或竞选资格。
func recoverConfigurationElection(t testing.TB, network *raftNetwork) *RaftNode {
	t.Helper()
	clear(network.blocked)
	drainConfigurationNetwork(t, network)
	for attempt := 0; attempt < len(network.nodes)*3+4; attempt++ {
		var candidate *RaftNode
		var lastIndex, lastTerm uint64
		// 同样新鲜的候选者轮换，避免测试驱动永久只让一个落后成员视图的节点竞选。
		for offset := 0; offset < len(network.nodes); offset++ {
			id := uint64((offset+attempt)%len(network.nodes) + 1)
			node := network.nodes[id]
			if !node.quorum().voter(id) {
				continue
			}
			index, err := node.storage.LastIndex()
			require.NoError(t, err)
			term, err := node.storage.Term(index)
			require.NoError(t, err)
			if candidate == nil || term > lastTerm || term == lastTerm && index > lastIndex {
				candidate, lastIndex, lastTerm = node, index, term
			}
		}
		require.NotNil(t, candidate)
		var out []RaftMessage
		var err error
		if candidate.role == RaftLeader {
			out, err = candidate.Heartbeat()
		} else {
			out, err = candidate.Campaign()
		}
		require.NoError(t, err)
		network.queue = append(network.queue, out...)
		drainConfigurationNetwork(t, network)
		if candidate.role == RaftLeader {
			return candidate
		}
		if attempt == len(network.nodes)*3+3 {
			for id, node := range network.nodes {
				status, _ := node.Status()
				t.Logf("node %d: %+v quorum=%+v votes=%v", id, status, node.quorum(), node.votes)
			}
		}
	}
	t.Fatal("配置网络恢复后未能选出 Leader")
	return nil
}

func TestRaftConfigurationElection_LearnerVotePersistence(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			config := RaftConfig{GroupID: "election", NodeID: 4, Voters: []uint64{1, 2, 3}, Learners: []uint64{4, 5}}
			path := filepath.Join(t.TempDir(), "learner.wal")
			storage, err := CreateRaftStorage(path, config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, storage.Close()) })
			require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			message := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 5, To: 4, Term: 2, Index: 2, LogTerm: 1}
			encoded, err := EncodeRaftPacket(message)
			require.NoError(t, err)
			message, err = DecodeRaftPacket(encoded)
			require.NoError(t, err)
			incoming, err := node.prepareIncoming(message)
			require.NoError(t, err)
			require.EqualValues(t, 1, node.hard.Term)
			require.Zero(t, node.hard.Vote)
			if fail {
				storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
				require.ErrorIs(t, incoming.persist(), io.ErrUnexpectedEOF)
				out, err := node.advanceIncoming(incoming)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Empty(t, out)
				require.Zero(t, node.hard.Vote)
			} else {
				gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
				storage.journal.file = gate
				done := make(chan struct{})
				var persistErr error
				t.Cleanup(func() {
					select {
					case <-gate.resume:
					default:
						close(gate.resume)
					}
					waitStorageSave(t, done)
				})
				go func() { defer close(done); persistErr = incoming.persist() }()
				waitStorageSave(t, gate.entered)
				out, err := node.advanceIncoming(incoming)
				require.ErrorIs(t, err, ErrRaftStorageBusy)
				require.Empty(t, out)
				require.Zero(t, node.hard.Vote)
				close(gate.resume)
				waitStorageSave(t, done)
				require.NoError(t, persistErr)
				require.Zero(t, node.hard.Vote, "Sync 返回不提前发布选票")
				out, err = node.advanceIncoming(incoming)
				require.NoError(t, err)
				require.False(t, out[0].Reject)
				require.EqualValues(t, 5, node.hard.Vote)
				require.Nil(t, node.configuration)
				_, err = node.Campaign()
				require.ErrorIs(t, err, ErrRaftNotVoter)
				store := Store{index: 1}
				require.NoError(t, node.Compact(store.Snapshot()))
			}
			require.NoError(t, storage.Close())
			storage, err = OpenRaftStorage(path, config)
			require.NoError(t, err)
			node, err = NewRaftNode(storage)
			require.NoError(t, err)
			require.EqualValues(t, 5, node.hard.Vote, "完整写出但 Sync 失败时仍可能恢复已保存选票")
			_, err = node.Campaign()
			require.ErrorIs(t, err, ErrRaftNotVoter)
			// 同任期另一候选者不能从重启后的 Learner 取得第二张票。
			message.From = 1
			out, err := node.Step(message)
			require.NoError(t, err)
			require.True(t, out[0].Reject)
			require.EqualValues(t, 5, node.hard.Vote)
		})
	}
}

func TestRaftConfigurationElection_ConfigurationMemberCheckpoint(t *testing.T) {
	// 存储层可校验核心尚未开放的新成员格式，检查点不能丢失已接纳的成员选票。
	config := RaftConfig{GroupID: "checkpoint", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2}}
	path := filepath.Join(t.TempDir(), "vote.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	data, err := encodeRaftConfigurationChange(storage.config, []uint64{1}, []uint64{2, 6})
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 2}, Entries: []RaftEntry{
		{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: data},
		{Index: 2, Term: 1, Type: RaftEntryConfigurationFinal, Data: data},
	}}))
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Vote: 6, Commit: 2}}))
	store := Store{index: 2}
	require.NoError(t, storage.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	require.EqualValues(t, 6, storage.state.hard.Vote)
	require.ErrorIs(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Vote: 2, Commit: 2}}), ErrInvalidRaftUpdate)
	_, err = NewRaftNode(storage)
	require.ErrorIs(t, err, ErrRaftConfigurationUnsupported, "检查点可恢复不等于核心已开放未知成员通信")
}

func TestRaftConfigurationElection_RejectsStaleCandidate(t *testing.T) {
	network := knownConfigurationNetwork(t)
	node := network.nodes[2]
	_, err := node.Step(RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 1, To: 2, Term: 2, Request: 1, Index: 1, LogTerm: 1, Entries: []RaftEntry{{Index: 2, Term: 2}}})
	require.NoError(t, err)
	for _, last := range []struct{ index, term uint64 }{{99, 1}, {1, 2}} {
		message := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 4, To: 2, Term: 2, Index: last.index, LogTerm: last.term}
		require.True(t, node.validMessage(message))
		out, err := node.Step(message)
		require.NoError(t, err)
		require.True(t, out[0].Reject)
		require.Zero(t, node.hard.Vote)
		require.Nil(t, node.configuration)
	}
}

func TestRaftConfigurationElection_InFlightRequest(t *testing.T) {
	config := knownConfigurationConfig()
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "pending.wal"), config)
	require.NoError(t, err)
	defer storage.Close()
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	election, err := node.prepareCampaign()
	require.NoError(t, err)
	request := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 4, To: 1, Term: 99}
	require.True(t, node.observePersistence(request))
	require.True(t, election.revoked)
	require.EqualValues(t, 99, node.termHint)
	require.Zero(t, node.hard.Term)
	require.NoError(t, election.persist())
	out, err := node.advanceElection(election)
	require.NoError(t, err)
	require.Empty(t, out)
	require.Equal(t, RaftFollower, node.role)
	incoming, err := node.prepareIncoming(request)
	require.NoError(t, err)
	require.NoError(t, incoming.persist())
	out, err = node.advanceIncoming(incoming)
	require.NoError(t, err)
	require.False(t, out[0].Reject)
	require.EqualValues(t, 4, node.hard.Vote)
	require.False(t, node.quorum().voter(4))
}

func TestRaftConfigurationElection_RejectsUnknownAndRemoved(t *testing.T) {
	network := knownConfigurationNetwork(t)
	_, out, err := network.nodes[1].proposeConfiguration([]uint64{1, 2, 3}, []uint64{4})
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, out, err = network.nodes[1].completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	for _, from := range []uint64{4, 5, 99} {
		for _, wrongGroup := range []bool{false, true} {
			if from == 4 && !wrongGroup {
				continue
			}
			node := network.nodes[1]
			message := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: from, To: 1, Term: 99, Index: 99, LogTerm: 99}
			if wrongGroup {
				message.Cluster[0] ^= 1
			}
			require.True(t, validRaftMessage(message))
			hard, role, hint := node.hard, node.role, node.termHint
			out, err := node.Step(message)
			require.ErrorIs(t, err, ErrInvalidRaftMessage)
			require.Empty(t, out)
			require.Equal(t, hard, node.hard)
			require.Equal(t, role, node.role)
			require.Equal(t, hint, node.termHint)
		}
	}
	removed := network.nodes[5]
	// 被移除目标可能错过最终提交通知，先让它确实发布退出配置，再验证本地失权。
	last, err := removed.storage.LastIndex()
	require.NoError(t, err)
	term, err := removed.storage.Term(last)
	require.NoError(t, err)
	_, err = removed.Step(RaftMessage{Cluster: removed.cluster, Type: RaftAppendRequest, From: 1, To: 5, Term: 1, Request: 1, Index: last, LogTerm: term, Commit: network.nodes[1].hard.Commit})
	require.NoError(t, err)
	require.False(t, removed.member(5))
	message := RaftMessage{Cluster: removed.cluster, Type: RaftVoteRequest, From: 4, To: 5, Term: 99, Index: 99, LogTerm: 99}
	out, err = removed.Step(message)
	require.NoError(t, err)
	require.True(t, out[0].Reject, "本地已退出成员不得产生新选票")
	require.Zero(t, removed.hard.Vote)
	require.ErrorIs(t, network.disks[5].Save(RaftUpdate{HardState: RaftHardState{Term: 100, Vote: 4, Commit: removed.hard.Commit}}), ErrInvalidRaftUpdate)
}

func TestRaftConfigurationElection_ProcessHelper(t *testing.T) {
	path := os.Getenv("VIVID_CONFIGURATION_VOTE_CRASH_PATH")
	if path == "" {
		return
	}
	config := knownConfigurationConfig()
	config.NodeID = 4
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	incoming, err := node.prepareIncoming(RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 5, To: 4, Term: 2})
	require.NoError(t, err)
	require.NoError(t, incoming.persist())
	fmt.Println("ready")
	<-time.After(time.Minute)
	t.Fatal("helper was not terminated")
}

func TestRaftConfigurationElection_ProcessCrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.wal")
	command := exec.Command(os.Args[0], "-test.run=^TestRaftConfigurationElection_ProcessHelper$", "-test.timeout=30s")
	command.Env = append(os.Environ(), "VIVID_CONFIGURATION_VOTE_CRASH_PATH="+path)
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
		t.Fatal("helper did not persist vote")
	}
	require.NoError(t, command.Process.Kill())
	require.Error(t, command.Wait())
	config := knownConfigurationConfig()
	config.NodeID = 4
	storage, err := OpenRaftStorage(path, config)
	require.NoError(t, err)
	defer storage.Close()
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	require.EqualValues(t, 5, node.hard.Vote)
	require.Nil(t, node.configuration)
	_, err = node.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	out, err := node.Step(RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 1, To: 4, Term: 2})
	require.NoError(t, err)
	require.True(t, out[0].Reject, "刷盘后发布前强制退出也不能在恢复后同任期改票")
}
