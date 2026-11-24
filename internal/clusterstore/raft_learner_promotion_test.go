package clusterstore

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// rejectLearnerPromotion 同时检查拒绝不能追加日志、改变角色或消耗请求编号。
func rejectLearnerPromotion(t testing.TB, node *RaftNode, voters, learners []uint64) {
	t.Helper()
	before, err := node.Status()
	require.NoError(t, err)
	peers, err := node.Peers()
	require.NoError(t, err)
	configuration, read, sequence, hint := node.configuration, node.read, node.sequence, node.termHint
	index, out, err := node.proposeConfiguration(voters, learners)
	require.ErrorIs(t, err, ErrRaftLearnerNotReady)
	require.Zero(t, index)
	require.Empty(t, out)
	after, err := node.Status()
	require.NoError(t, err)
	require.Equal(t, before, after)
	actual, err := node.Peers()
	require.NoError(t, err)
	require.Equal(t, peers, actual)
	require.Same(t, configuration, node.configuration)
	require.Same(t, read, node.read)
	require.Equal(t, sequence, node.sequence)
	require.Equal(t, hint, node.termHint)
	require.Nil(t, node.pending)
}

func TestRaftLearnerPromotion_RequiresAllNewVoters(t *testing.T) {
	for _, blocked := range [][]uint64{{4}, {5}, {4, 5}} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			network := knownConfigurationNetwork(t)
			leader := network.nodes[1]
			for _, id := range blocked {
				network.blocked[id] = true
			}
			index, out, err := leader.Propose([]byte("before-promotion"))
			require.NoError(t, err)
			network.queue = out
			network.drain(t)
			require.Equal(t, index, leader.hard.Commit, "落后 Learner 不影响旧组继续写入")
			_, err = leader.beginRead()
			require.NoError(t, err)
			before := network.disks[1].saves
			rejectLearnerPromotion(t, leader, []uint64{5, 1, 4}, []uint64{3, 2})
			require.Equal(t, before, network.disks[1].saves)
			clear(network.blocked)
			out, err = leader.Heartbeat()
			require.NoError(t, err)
			network.queue = out
			network.drain(t)
			index, out, err = leader.proposeConfiguration([]uint64{5, 1, 4}, []uint64{3, 2})
			require.NoError(t, err)
			require.Nil(t, leader.read, "接纳变更时才作废旧读确认")
			network.queue = out
			network.drain(t)
			require.Equal(t, index, leader.hard.Commit)
			_, out, err = leader.completeConfiguration()
			require.NoError(t, err)
			network.queue = out
			drainConfigurationNetwork(t, network)
			require.EqualValues(t, 2, leader.configurationVersion())
		})
	}
}

func TestRaftLearnerPromotion_RequiresUncommittedTail(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	network.blocked[2], network.blocked[3], network.blocked[4] = true, true, true
	commit := leader.hard.Commit
	index, out, err := leader.Propose([]byte("uncommitted-tail"))
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.Greater(t, index, commit)
	require.Equal(t, commit, leader.peers[4].match)
	require.Equal(t, commit, leader.hard.Commit)
	rejectLearnerPromotion(t, leader, []uint64{1, 4}, []uint64{2, 3, 5})
	delete(network.blocked, 4)
	out, err = leader.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.Equal(t, index, leader.peers[4].match)
	require.Equal(t, commit, leader.hard.Commit, "Learner 确认不能代替旧组多数派")
	_, _, err = leader.proposeConfiguration([]uint64{1, 4}, []uint64{2, 3, 5})
	require.NoError(t, err, "晋升只要求日志持久化，不要求旧提案已提交或业务已应用")
	require.NotEmpty(t, leader.quorum().outgoing)
}

func TestRaftLearnerPromotion_NewLeaderMustConfirmAgain(t *testing.T) {
	network := knownConfigurationNetwork(t)
	old := network.nodes[1]
	previous := old.peers[4].match
	network.blocked[4] = true
	old.follow(0)
	network.campaign(t, 1)
	network.drain(t)
	require.Equal(t, RaftLeader, old.role)
	require.Greater(t, old.hard.Commit, previous)
	require.Zero(t, old.peers[4].match, "复制确认不能跨 Leader 任期保留")
	rejectLearnerPromotion(t, old, []uint64{1, 4}, []uint64{2, 3, 5})
	delete(network.blocked, 4)
	out, err := old.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, _, err = old.proposeConfiguration([]uint64{1, 4}, []uint64{2, 3, 5})
	require.NoError(t, err)
}

func TestRaftLearnerPromotion_UsesPublishedRoles(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	_, out, err := leader.proposeConfiguration([]uint64{1, 4, 5}, []uint64{2, 3})
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, out, err = leader.completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.True(t, leader.config.voter(2))
	require.False(t, leader.quorum().voter(2))
	network.blocked[2] = true
	_, out, err = leader.Propose([]byte("after-demotion"))
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	rejectLearnerPromotion(t, leader, []uint64{1, 2, 4}, []uint64{3, 5})
	delete(network.blocked, 2)
	out, err = leader.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, out, err = leader.proposeConfiguration([]uint64{1, 2, 4}, []uint64{3, 5})
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, out, err = leader.completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.EqualValues(t, 3, leader.configurationVersion())
	require.True(t, leader.quorum().voter(2))
}

func TestRaftLearnerPromotion_DelayedAndStaleAck(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	_, out, err := leader.Propose([]byte("held-ack"))
	require.NoError(t, err)
	var request RaftMessage
	for _, m := range out {
		if m.To == 4 {
			request = m
		} else {
			network.queue = append(network.queue, m)
		}
	}
	network.blocked[4] = true
	network.drain(t)
	reply, err := network.nodes[4].Step(request)
	require.NoError(t, err)
	last, err := network.nodes[4].storage.LastIndex()
	require.NoError(t, err)
	require.Equal(t, leader.hard.Commit, last, "副本可以已持久化，但 Leader 尚无确认")
	rejectLearnerPromotion(t, leader, []uint64{1, 4}, []uint64{2, 3, 5})
	for _, stale := range []func(*RaftMessage){
		func(m *RaftMessage) { m.Request++ },
		func(m *RaftMessage) { m.Index-- },
		func(m *RaftMessage) { m.Reject, m.Match, m.Hint = true, 0, 1 },
	} {
		m := reply[0]
		stale(&m)
		_, err := leader.Step(m)
		require.NoError(t, err)
		rejectLearnerPromotion(t, leader, []uint64{1, 4}, []uint64{2, 3, 5})
	}
	// 同一批次的合法确认可推进 Match；追加后旧确认不能确认新的日志末尾。
	_, err = leader.Step(reply[0])
	require.NoError(t, err)
	_, out, err = leader.Propose([]byte("new-tail"))
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, err = leader.Step(reply[0])
	require.NoError(t, err)
	rejectLearnerPromotion(t, leader, []uint64{1, 4}, []uint64{2, 3, 5})
	delete(network.blocked, 4)
	out, err = leader.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, _, err = leader.proposeConfiguration([]uint64{1, 4}, []uint64{2, 3, 5})
	require.NoError(t, err)
}

func TestRaftLearnerPromotion_SnapshotRequiresDoneAndTail(t *testing.T) {
	network, sender, receiver, budget := transferConfigurationFixture(t, 1, SnapshotTransferLimits{}, []uint64{1, 2}, []uint64{3})
	leader := network.nodes[1]
	now := time.Now()
	frame, err := sender.Send(3, now)
	require.NoError(t, err)
	for count := 0; ; count++ {
		require.Less(t, count, 10)
		packet := decodeTransferFrame(t, frame)
		packet.Data = bytes.Clone(packet.Data)
		frame.Release()
		ack, _, err := receiver.Step(packet, now)
		require.NoError(t, err)
		response := decodeTransferFrame(t, ack)
		ack.Release()
		rejectLearnerPromotion(t, leader, []uint64{1, 3}, []uint64{2})
		if response.Done {
			// 传输期间又追加一条，快照安装确认不能证明其后日志已保存。
			_, out, err := leader.Propose([]byte("after-snapshot"))
			require.NoError(t, err)
			network.queue = out
			network.drain(t)
			_, out, err = sender.Step(response, now)
			require.NoError(t, err)
			rejectLearnerPromotion(t, leader, []uint64{1, 3}, []uint64{2})
			delete(network.blocked, 3)
			network.queue = out
			network.drain(t)
			_, _, err = leader.proposeConfiguration([]uint64{1, 3}, []uint64{2})
			require.NoError(t, err)
			break
		}
		frame, _, err = sender.Step(response, now)
		require.NoError(t, err)
	}
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}

func TestRaftLearnerPromotion_PersistenceBoundary(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			config := RaftConfig{GroupID: "promotion", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2}}
			source, err := CreateRaftStorage(filepath.Join(t.TempDir(), "source.wal"), config)
			require.NoError(t, err)
			t.Cleanup(func() { source.Close() })
			leader, err := NewRaftNode(source)
			require.NoError(t, err)
			out, err := leader.Campaign()
			require.NoError(t, err)
			require.Len(t, out, 1)
			config.NodeID = 2
			target, err := CreateRaftStorage(filepath.Join(t.TempDir(), "target.wal"), config)
			require.NoError(t, err)
			t.Cleanup(func() { target.Close() })
			follower, err := NewRaftNode(target)
			require.NoError(t, err)
			gate := &storageSyncGate{journalFile: target.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
			if failed {
				gate.journalFile = &failingJournalFile{journalFile: target.journal.file, syncErr: io.ErrUnexpectedEOF}
			}
			target.journal.file = gate
			incoming, err := follower.prepareIncoming(out[0])
			require.NoError(t, err)
			done := make(chan struct{})
			var saveErr error
			go func() { saveErr = incoming.persist(); close(done) }()
			t.Cleanup(func() {
				select {
				case <-gate.resume:
				default:
					close(gate.resume)
				}
				waitStorageSave(t, done)
			})
			waitStorageSave(t, gate.entered)
			image := raftJournalImage(t, source)
			rejectLearnerPromotion(t, leader, []uint64{1, 2}, nil)
			require.Equal(t, image, raftJournalImage(t, source), "拒绝晋升不写入任何 WAL 字节")
			close(gate.resume)
			waitStorageSave(t, done)
			rejectLearnerPromotion(t, leader, []uint64{1, 2}, nil)
			if failed {
				require.ErrorIs(t, saveErr, io.ErrUnexpectedEOF)
				out, err = follower.advanceIncoming(incoming)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Empty(t, out)
				return
			}
			require.NoError(t, saveErr)
			out, err = follower.advanceIncoming(incoming)
			require.NoError(t, err)
			require.Len(t, out, 1)
			rejectLearnerPromotion(t, leader, []uint64{1, 2}, nil)
			_, err = leader.Step(out[0])
			require.NoError(t, err)
			_, _, err = leader.proposeConfiguration([]uint64{1, 2}, nil)
			require.NoError(t, err)
			require.Equal(t, []uint64{1, 2}, leader.quorum().incoming)
			require.Equal(t, []uint64{1}, leader.quorum().outgoing)
		})
	}
}

func TestRaftLearnerPromotion_RemovalAndMissingPeer(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	delete(leader.peers, 4)
	rejectLearnerPromotion(t, leader, []uint64{1, 4}, []uint64{2, 3, 5})
	// 移除不可达的旧 voter 无须先将它追平。
	network.blocked[3] = true
	_, out, err := leader.proposeConfiguration([]uint64{1, 2}, []uint64{3, 5})
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	_, out, err = leader.completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	require.False(t, leader.member(4))
	rejectLearnerPromotion(t, leader, []uint64{1, 2, 4}, []uint64{3, 5})
}
