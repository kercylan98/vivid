package clusterstore

import (
	"errors"
	"io"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRaftNodeConfiguration_ElectionMajorities(t *testing.T) {
	for _, first := range []uint64{2, 4} {
		network := knownConfigurationNetwork(t)
		leader := network.nodes[1]
		_, out, err := leader.proposeConfiguration([]uint64{1, 4, 5}, []uint64{2, 3})
		require.NoError(t, err)
		network.queue = out
		network.drain(t)
		leader.follow(0)
		out, err = leader.Campaign()
		require.NoError(t, err)
		require.Len(t, out, 4)
		vote := leader.message(RaftVoteResponse, 1, 0, 0, 0)
		vote.From = first
		_, err = leader.Step(vote)
		require.NoError(t, err)
		require.Equal(t, RaftCandidate, leader.role, "只有一组多数派不能当选")
		vote.From = 6 - first
		_, err = leader.Step(vote)
		require.NoError(t, err)
		require.Equal(t, RaftLeader, leader.role)
	}
}

func TestRaftNodeConfiguration_UncommittedRollback(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	index, _, err := leader.proposeConfiguration([]uint64{1, 4, 5}, []uint64{2, 3})
	require.NoError(t, err)
	_, err = leader.beginRead()
	require.NoError(t, err)
	require.NotNil(t, leader.read)
	require.NotNil(t, leader.configuration)
	// 另一旧投票成员以更高任期普通条目替换尚未复制的联合后缀。
	packet := RaftMessage{Cluster: leader.cluster, Type: RaftAppendRequest, From: 2, To: 1, Term: 2, Request: 1, Index: index - 1, LogTerm: 1,
		Entries: []RaftEntry{{Index: index, Term: 2}}}
	out, err := leader.Step(packet)
	require.NoError(t, err)
	require.False(t, out[0].Reject)
	require.Nil(t, leader.configuration)
	require.Nil(t, leader.read)
	require.Equal(t, []uint64{1, 2, 3}, leader.quorum().incoming)
	require.Empty(t, leader.quorum().outgoing)
	require.False(t, leader.quorum().voter(4), "未提交晋升被覆盖后立即撤销投票权")
	require.Equal(t, RaftFollower, leader.role)
	require.Empty(t, leader.peers)
}

func TestRaftNodeConfiguration_FinalUsesNewMajority(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	retained := leader.peers[4]
	_, out, err := leader.proposeConfiguration([]uint64{1, 4, 5}, nil)
	require.NoError(t, err)
	require.Same(t, retained, leader.peers[4], "角色变化保留在途复制进度")
	network.queue = out
	network.drain(t)
	joint := leader.configuration.jointIndex
	network.blocked[2], network.blocked[3] = true, true
	final, out, err := leader.completeConfiguration()
	require.NoError(t, err)
	require.Equal(t, joint, leader.hard.Commit)
	require.Positive(t, leader.configuration.finalIndex)
	require.Empty(t, leader.quorum().outgoing, "完成记录落盘后使用新多数派，稳定版本仍等待提交")
	require.EqualValues(t, 1, leader.configurationVersion())
	network.queue = out
	network.drain(t)
	require.Equal(t, final, leader.hard.Commit, "旧多数派退出不阻止完成记录由新多数派提交")
	clear(network.blocked)
	out, err = leader.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	require.Zero(t, leader.configuration.jointIndex)
	require.Nil(t, leader.peers[2])
	require.Nil(t, leader.peers[3])
	require.Same(t, retained, leader.peers[4])
}

// deliverConfigurationNetwork 允许退出成员的迟到消息被拒绝，但拒绝不得观察任期或改变角色。
func deliverConfigurationNetwork(t testing.TB, network *raftNetwork, index int) {
	t.Helper()
	m := network.queue[index]
	network.queue = append(network.queue[:index], network.queue[index+1:]...)
	if network.blocked[m.From] || network.blocked[m.To] {
		return
	}
	node := network.nodes[m.To]
	hard, role, hint := node.hard, node.role, node.termHint
	out, err := node.Step(m)
	if err != nil {
		require.ErrorIs(t, err, ErrInvalidRaftMessage, "message %+v", m)
		require.Equal(t, hard, node.hard)
		require.Equal(t, role, node.role)
		require.Equal(t, hint, node.termHint)
		require.Empty(t, out)
	}
	network.queue = append(network.queue, out...)
	network.check(t)
}

func drainConfigurationNetwork(t testing.TB, network *raftNetwork) {
	t.Helper()
	for count := 0; len(network.queue) > 0; count++ {
		require.Less(t, count, 10000)
		deliverConfigurationNetwork(t, network, 0)
	}
}

func runConfigurationNetwork(t testing.TB, operations []byte) {
	t.Helper()
	network := knownConfigurationNetwork(t)
	for step := 0; step+3 < len(operations); step += 4 {
		id := uint64(operations[step+1]%5 + 1)
		node := network.nodes[id]
		choice := int(operations[step+2])<<8 | int(operations[step+3])
		switch operations[step] % 10 {
		case 0:
			if node.role != RaftLeader && node.quorum().voter(id) {
				network.campaign(t, id)
			}
		case 1:
			if node.role == RaftLeader {
				_, out, err := node.Propose(operations[step : step+4])
				require.NoError(t, err)
				network.queue = append(network.queue, out...)
			}
		case 2:
			if node.role == RaftLeader {
				out, err := node.Heartbeat()
				require.NoError(t, err)
				network.queue = append(network.queue, out...)
			}
		case 3:
			network.blocked[id] = !network.blocked[id]
		case 4:
			var err error
			network.nodes[id], err = newRaftNode(network.disks[id])
			require.NoError(t, err)
		case 5:
			if len(network.queue) > 0 && len(network.queue) < 1000 {
				network.queue = append(network.queue, network.queue[choice%len(network.queue)])
			}
		case 6:
			if len(network.queue) > 0 {
				index := choice % len(network.queue)
				network.queue = append(network.queue[:index], network.queue[index+1:]...)
			}
		case 7:
			if node.role == RaftLeader && (node.configuration == nil || node.configuration.jointIndex == 0) {
				var voters, learners []uint64
				for member := uint64(1); member <= 5; member++ {
					if member == 1 || choice&(1<<member) != 0 {
						voters = append(voters, member)
					} else {
						learners = append(learners, member)
					}
				}
				current := node.config
				if node.configuration != nil {
					current = node.configuration.stable
				}
				if slices.Equal(current.Voters, voters) && slices.Equal(current.Learners, learners) {
					break
				}
				hard, role, sequence := node.hard, node.role, node.sequence
				progress, saves := node.configuration, network.disks[id].saves
				_, out, err := node.proposeConfiguration(voters, learners)
				if err != nil {
					require.ErrorIs(t, err, ErrRaftLearnerNotReady)
					require.Empty(t, out)
					require.Equal(t, hard, node.hard)
					require.Equal(t, role, node.role)
					require.Equal(t, sequence, node.sequence)
					require.Same(t, progress, node.configuration)
					require.Equal(t, saves, network.disks[id].saves)
				}
				network.queue = append(network.queue, out...)
			}
		case 8:
			if progress := node.configuration; node.role == RaftLeader && progress != nil && progress.jointIndex != 0 && progress.jointIndex <= node.hard.Commit && progress.finalIndex == 0 {
				_, out, err := node.completeConfiguration()
				require.NoError(t, err)
				network.queue = append(network.queue, out...)
			}
		case 9:
			if node.role == RaftLeader {
				out, err := node.beginRead()
				if err != nil {
					require.True(t, errors.Is(err, ErrRaftReadNotReady) || errors.Is(err, ErrRaftReadPending))
				}
				network.queue = append(network.queue, out...)
			}
		}
		if len(network.queue) > 0 {
			deliverConfigurationNetwork(t, network, choice%len(network.queue))
		}
		network.check(t)
	}
	clear(network.blocked)
	drainConfigurationNetwork(t, network)
	leader := recoverConfigurationElection(t, network)
	index, out, err := leader.Propose([]byte("recovered"))
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	for id, node := range network.nodes {
		require.Equal(t, index, node.hard.Commit, "恢复后 node %d 须追平已提交日志", id)
		require.Equal(t, leader.configurationVersion(), node.configurationVersion())
		require.Equal(t, leader.quorum(), node.quorum())
	}
}

func TestRaftNodeConfiguration_RandomNetwork(t *testing.T) {
	for seed := int64(0); seed < 32; seed++ {
		operations := make([]byte, 1024)
		_, err := rand.New(rand.NewSource(seed)).Read(operations)
		require.NoError(t, err)
		runConfigurationNetwork(t, operations)
	}
}

func FuzzRaftNode_ConfigurationNetwork(f *testing.F) {
	f.Add([]byte{7, 0, 0, 48, 2, 0, 0, 1, 8, 0, 0, 2})
	for seed := int64(0); seed < 4; seed++ {
		operations := make([]byte, 128)
		rand.New(rand.NewSource(seed)).Read(operations)
		f.Add(operations)
	}
	f.Fuzz(func(t *testing.T, operations []byte) {
		if len(operations) <= 1024 {
			runConfigurationNetwork(t, operations)
		}
	})
}

func TestRaftNodeConfiguration_SaveFailureDoesNotPublish(t *testing.T) {
	node, storage, path := newProposalNode(t, []uint64{1, 2, 3})
	storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
	_, out, err := node.proposeConfiguration([]uint64{1, 2}, []uint64{3})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Empty(t, out)
	require.Nil(t, node.configuration)
	require.Nil(t, storage.state.configuration)
	require.Error(t, node.available())
	require.NoError(t, storage.Close())
	restored, err := OpenRaftStorage(path, storage.config)
	require.NoError(t, err)
	defer restored.Close()
	recovered, err := NewRaftNode(restored)
	require.NoError(t, err)
	require.NotNil(t, recovered.configuration, "完整写出但 Sync 失败的配置可能在恢复后存在")
	require.NotEmpty(t, recovered.quorum().outgoing)
}

func TestRaftNodeConfiguration_DriverRejectsUnknownTarget(t *testing.T) {
	for _, busy := range []bool{false, true} {
		driver, ctx, gate := newIncomingDriver(t)
		data, err := encodeRaftConfigurationChange(driver.node.config, []uint64{1, 2, 4}, []uint64{3})
		require.NoError(t, err)
		packet := RaftMessage{Cluster: driver.node.cluster, Type: RaftAppendRequest, From: 2, To: 1, Term: 100, Request: 8, Index: 1, LogTerm: 1,
			Entries: []RaftEntry{{Index: 2, Term: 100, Type: RaftEntryConfiguration, Data: data}}}
		require.True(t, validRaftMessage(packet))
		require.False(t, driver.node.validMessage(packet), "目标中未登记的成员须在观察任期前拒绝")
		if busy {
			ctx.message = incomingWire(t, driver, RaftVoteRequest)
			driver.OnReceive(ctx)
			waitStorageSave(t, gate.entered)
		}
		hard, role, hint := driver.node.hard, driver.node.role, driver.node.termHint
		encoded, err := EncodeRaftPacket(packet)
		require.NoError(t, err)
		ctx.message = &RaftWire{Data: encoded}
		driver.OnReceive(ctx)
		require.Equal(t, hard, driver.node.hard)
		require.Equal(t, role, driver.node.role)
		require.Equal(t, hint, driver.node.termHint)
		require.Nil(t, driver.node.configuration)
		require.Empty(t, ctx.system.box.replies)
		if busy {
			close(gate.resume)
			receiveOperation(t, driver, ctx)
			response, err := DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
			require.NoError(t, err)
			require.False(t, response.Reject, "被拒绝配置不能撤销原授票应答")
		}
	}
}

func knownConfigurationNetwork(t testing.TB) *raftNetwork {
	t.Helper()
	network := newRaftConfigurationNetwork(t, []uint64{1, 2, 3}, []uint64{4, 5})
	network.campaign(t, 1)
	network.drain(t)
	return network
}

func TestRaftNodeConfiguration_JointMajorities(t *testing.T) {
	for _, blocked := range [][]uint64{{2, 3}, {4, 5}} {
		network := knownConfigurationNetwork(t)
		leader := network.nodes[1]
		for _, id := range blocked {
			network.blocked[id] = true
		}
		index, out, err := leader.proposeConfiguration([]uint64{1, 4, 5}, []uint64{2, 3})
		require.NoError(t, err)
		network.queue = out
		network.drain(t)
		require.EqualValues(t, 1, leader.hard.Commit, "只有旧组或新组多数派都不能提交联合记录")
		require.Equal(t, index, leader.configuration.jointIndex)
		_, _, err = leader.completeConfiguration()
		require.ErrorIs(t, err, ErrRaftConfigurationInProgress)
		clear(network.blocked)
		out, err = leader.Heartbeat()
		require.NoError(t, err)
		network.queue = out
		network.drain(t)
		require.Equal(t, index, leader.hard.Commit)
		read, err := leader.beginRead()
		require.NoError(t, err)
		require.Len(t, read, 4)
		for _, request := range read {
			if request.To == blocked[0] || request.To == blocked[1] {
				continue
			}
			response, err := network.nodes[request.To].Step(request)
			require.NoError(t, err)
			_, err = leader.Step(response[0])
			require.NoError(t, err)
		}
		require.False(t, leader.read.ready, "读确认同样要求两个多数派")
		request := leader.read.request
		index, out, err = leader.completeConfiguration()
		require.NoError(t, err)
		require.Nil(t, leader.read, "配置持久化不能继续复用旧读轮次")
		network.queue = out
		network.drain(t)
		require.Equal(t, index, leader.hard.Commit)
		require.EqualValues(t, 2, leader.configurationVersion())
		require.Zero(t, leader.configuration.jointIndex)
		leader.readResponse(RaftMessage{Type: RaftReadResponse, From: 2, Term: leader.hard.Term, Request: request, Index: 2})
		require.Nil(t, leader.read)
		read, err = leader.beginRead()
		require.NoError(t, err)
		require.Len(t, read, 2, "旧投票成员降为 Learner 后不再参与读确认")
		for _, m := range read {
			require.Contains(t, []uint64{4, 5}, m.To)
		}
		status, err := network.nodes[2].Status()
		require.NoError(t, err)
		require.True(t, status.Learner)
		require.False(t, status.Removed)
		_, err = network.nodes[2].Campaign()
		require.ErrorIs(t, err, ErrRaftNotVoter)
	}
}

func TestRaftNodeConfiguration_SingleCannotCommitNewQuorum(t *testing.T) {
	network := newRaftConfigurationNetwork(t, []uint64{1}, []uint64{2, 3})
	network.campaign(t, 1)
	network.drain(t)
	leader := network.nodes[1]
	network.blocked[2], network.blocked[3] = true, true
	_, out, err := leader.proposeConfiguration([]uint64{1, 2, 3}, nil)
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.EqualValues(t, 1, leader.hard.Commit, "联合记录不能由旧单节点快捷提交")
	_, _, err = leader.Propose([]byte("ordinary"))
	require.NoError(t, err)
	require.EqualValues(t, 1, leader.hard.Commit)
	clear(network.blocked)
	out, err = leader.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.EqualValues(t, 3, leader.hard.Commit)
}

func TestRaftNodeConfiguration_RemovedLeaderAndPromotedCampaign(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	_, out, err := leader.proposeConfiguration([]uint64{4, 5}, []uint64{2, 3})
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, out, err = leader.completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.Equal(t, RaftFollower, leader.role)
	require.Empty(t, leader.peers)
	status, err := leader.Status()
	require.NoError(t, err)
	require.True(t, status.Removed)
	require.False(t, status.Learner)
	_, err = leader.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	network.campaign(t, 4)
	network.drain(t)
	require.Equal(t, RaftLeader, network.nodes[4].role, "原 Learner 可在持久化晋升后竞选")
	index, out, err := network.nodes[4].Propose([]byte("after"))
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.Equal(t, index, network.nodes[4].hard.Commit)
	for _, id := range []uint64{2, 3, 4, 5} {
		require.EqualValues(t, 2, network.nodes[id].configurationVersion())
	}
	// 被移除成员的高任期消息不能扰动新配置。
	hard := network.nodes[4].hard
	m := RaftMessage{Cluster: leader.cluster, Type: RaftVoteRequest, From: 1, To: 4, Term: hard.Term + 100, Index: index, LogTerm: hard.Term}
	_, err = network.nodes[4].Step(m)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.Equal(t, hard, network.nodes[4].hard)
}

func TestRaftNodeConfiguration_PersistenceBoundaryAndRecovery(t *testing.T) {
	config := RaftConfig{GroupID: "known", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2, 3}}
	path := filepath.Join(t.TempDir(), "configuration.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	defer func() { storage.Close() }()
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	data, err := encodeRaftConfigurationChange(storage.config, []uint64{1, 2, 3}, nil)
	require.NoError(t, err)
	packet := RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 2, To: 1, Term: 1, Request: 1, Index: 1, LogTerm: 1,
		Entries: []RaftEntry{{Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: data}}}
	// 原 Learner 可补齐本地缺失的晋升日志，不按初始角色拒绝。
	require.True(t, node.validMessage(packet))
	encoded, err := EncodeRaftPacket(packet)
	require.NoError(t, err)
	packet, err = DecodeRaftPacket(encoded)
	require.NoError(t, err)
	incoming, err := node.prepareIncoming(packet)
	require.NoError(t, err)
	require.Nil(t, node.configuration)
	require.NoError(t, incoming.persist())
	require.Nil(t, node.configuration, "刷盘返回但尚未发布时不得改变多数派")
	out, err := node.advanceIncoming(incoming)
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.EqualValues(t, 2, node.configuration.jointIndex)
	require.Equal(t, []uint64{1, 2, 3}, node.quorum().incoming)
	require.Equal(t, []uint64{1}, node.quorum().outgoing)
	path = storage.path
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	require.EqualValues(t, 2, node.configuration.jointIndex, "重启后未提交联合记录也须恢复双多数派")
	require.Equal(t, RaftFollower, node.role)
}
