package clusterstore

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRaftLearner_ConfigurationAndRecovery(t *testing.T) {
	config := RaftConfig{GroupID: "learners", NodeID: 3, Voters: []uint64{2, 1}, Learners: []uint64{4, 3}, Version: 8}
	path := filepath.Join(t.TempDir(), "learner.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	config.Learners[0] = 99
	copy := storage.Configuration()
	require.Equal(t, []uint64{3, 4}, copy.Learners)
	copy.Learners[0] = 99
	require.Equal(t, []uint64{3, 4}, storage.Configuration().Learners)
	canonical := storage.Configuration()
	group, err := RaftControlGroup(canonical)
	require.NoError(t, err)
	reordered := canonical
	reordered.NodeID, reordered.Voters, reordered.Learners = 1, []uint64{2, 1}, []uint64{4, 3}
	reorderedGroup, err := RaftControlGroup(reordered)
	require.NoError(t, err)
	require.Equal(t, group, reorderedGroup)
	changed := canonical
	changed.Voters, changed.Learners = []uint64{1, 2, 3}, []uint64{4}
	changedGroup, err := RaftControlGroup(changed)
	require.NoError(t, err)
	require.NotEqual(t, group, changedGroup, "相同成员但不同角色仍是不同配置")
	for _, hard := range []RaftHardState{{Term: 1, Vote: 1}, {Term: 1, Vote: 3}} {
		require.ErrorIs(t, storage.Save(RaftUpdate{HardState: hard}), ErrInvalidRaftUpdate, "Learner 不可保存投票")
	}
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
	require.NoError(t, storage.Compact(remoteSnapshot(1, 1).Data))
	require.NoError(t, storage.InstallSnapshot(remoteSnapshot(2, 1)))
	require.NoError(t, storage.Close())
	rejected, err := OpenRaftStorage(path, changed)
	require.ErrorIs(t, err, ErrRaftIdentity)
	require.Nil(t, rejected)
	storage, err = OpenRaftStorage(path, canonical)
	require.NoError(t, err)
	require.Equal(t, canonical, storage.Configuration())
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	status, err := node.Status()
	require.NoError(t, err)
	require.True(t, status.Learner)
	require.EqualValues(t, 8, status.ConfigurationVersion)
	_, err = node.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	canonical.NodeID = 1
	voter, err := CreateRaftStorage(filepath.Join(t.TempDir(), "voter.wal"), canonical)
	require.NoError(t, err)
	defer voter.Close()
	require.ErrorIs(t, voter.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Vote: 3}}), ErrInvalidRaftUpdate, "投票成员不可把票投给 Learner")
}

func TestRaftLearner_InvalidMessagesDuringPersistence(t *testing.T) {
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "pending.wal"), RaftConfig{GroupID: "pending", NodeID: 1, Voters: []uint64{1, 2}, Learners: []uint64{3}})
	require.NoError(t, err)
	defer storage.Close()
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	election, err := node.prepareCampaign()
	require.NoError(t, err)
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftVoteResponse, RaftReadResponse, RaftAppendRequest} {
		message := RaftMessage{Cluster: node.cluster, Type: kind, From: 3, To: 1, Term: 99}
		if kind == RaftReadResponse {
			message.Index, message.Request = 1, 1
		} else if kind == RaftAppendRequest {
			message.Request = 1
		}
		require.True(t, validRaftMessage(message))
		require.False(t, node.observePersistence(message))
		require.False(t, election.revoked)
		require.Zero(t, node.termHint)
	}
	require.NoError(t, election.persist())
	_, err = node.advanceElection(election)
	require.NoError(t, err)
	require.Equal(t, RaftCandidate, node.role)
	require.EqualValues(t, 1, node.hard.Term)
}

func TestRaftLearner_InvalidConfiguration(t *testing.T) {
	for _, config := range []RaftConfig{
		{GroupID: "g", NodeID: 1, Learners: []uint64{1}},
		{GroupID: "g", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{0}},
		{GroupID: "g", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2, 2}},
		{GroupID: "g", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{1}},
		{GroupID: "g", NodeID: 3, Voters: []uint64{1}, Learners: []uint64{2}},
		{GroupID: "g", NodeID: 1, Voters: []uint64{1}, Learners: make([]uint64, maxRaftMembers)},
	} {
		_, err := normalizeRaftConfig(config)
		require.ErrorIs(t, err, ErrInvalidRaftConfig)
	}
	config := RaftConfig{GroupID: "g", NodeID: 1, Voters: []uint64{1}, Learners: make([]uint64, maxRaftMembers-1)}
	for i := range config.Learners {
		config.Learners[i] = uint64(i + 2)
	}
	canonical, err := normalizeRaftConfig(config)
	require.NoError(t, err, "总成员数量上界包含 Learner")
	data := encodeRaftConfig(canonical)
	require.True(t, validRaftConfigRecord(data))
	for size := range len(data) {
		require.False(t, validRaftConfigRecord(data[:size]))
	}
	for _, offset := range []int{27, 29} {
		invalid := bytes.Clone(data)
		invalid[offset], invalid[offset+1] = 255, 255
		require.False(t, validRaftConfigRecord(invalid))
	}
	invalid := canonical
	invalid.Learners = []uint64{1}
	require.False(t, validRaftConfigRecord(encodeRaftConfig(invalid)))
	// 未包含 Learner 数量字段的配置记录须明确拒绝。
	previous := append(bytes.Clone(data[:29]), data[31:]...)
	previous[8] = 4
	require.False(t, validRaftConfigRecord(previous))
}

func TestRaftLearner_ElectionAndReadQuorum(t *testing.T) {
	network := newRaftConfigurationNetwork(t, []uint64{1, 2}, []uint64{3})
	learner := network.nodes[3]
	_, err := learner.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	prepared, err := learner.prepareCampaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	require.Nil(t, prepared)
	require.Zero(t, network.disks[3].saves)
	votes, err := network.nodes[1].Campaign()
	require.NoError(t, err)
	require.Len(t, votes, 1)
	require.EqualValues(t, 2, votes[0].To)
	request := votes[0]
	request.To = 3
	disk, err := CreateRaftStorage(filepath.Join(t.TempDir(), "vote.wal"), learner.config)
	require.NoError(t, err)
	defer disk.Close()
	diskNode, err := NewRaftNode(disk)
	require.NoError(t, err)
	incoming, err := diskNode.prepareIncoming(request)
	require.NoError(t, err)
	require.NoError(t, incoming.persist())
	rejected, err := diskNode.advanceIncoming(incoming)
	require.NoError(t, err)
	require.True(t, rejected[0].Reject)
	require.Zero(t, diskNode.hard.Vote)
	request.Term++
	rejected, err = learner.Step(request)
	require.NoError(t, err)
	require.True(t, rejected[0].Reject)
	require.Zero(t, learner.hard.Vote)
	candidate := network.nodes[1]
	invalid := learner.message(RaftVoteResponse, 1, 0, 0, 0)
	invalid.Term = 99
	require.True(t, validRaftMessage(invalid))
	_, err = candidate.Step(invalid)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.Equal(t, RaftCandidate, candidate.role)
	require.EqualValues(t, 1, candidate.hard.Term)
	// Learner 观察到的有效任期来自投票成员，重试复制时 Leader 会先对齐该任期。
	network.queue = votes
	network.drain(t)
	network.campaign(t, 1)
	network.drain(t)
	leader := network.nodes[1]
	require.Equal(t, RaftLeader, leader.role)
	read, err := leader.beginRead()
	require.NoError(t, err)
	require.Len(t, read, 1)
	require.EqualValues(t, 2, read[0].To)
	ack := learner.message(RaftReadResponse, 1, read[0].Request, read[0].Index, 0)
	ack.Term = leader.hard.Term
	leader.readResponse(ack)
	require.False(t, leader.read.ready)
	_, err = leader.Step(ack)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	out, err := network.nodes[2].Step(read[0])
	require.NoError(t, err)
	_, err = leader.Step(out[0])
	require.NoError(t, err)
	require.True(t, leader.read.ready)
}

func TestRaftLearner_ReplicationQuorum(t *testing.T) {
	network := newRaftConfigurationNetwork(t, []uint64{1, 2, 3}, []uint64{4, 5})
	network.campaign(t, 1)
	network.drain(t)
	leader := network.nodes[1]
	network.blocked[2], network.blocked[3] = true, true
	index, out, err := leader.Propose([]byte("pending"))
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	for _, id := range []uint64{4, 5} {
		require.Equal(t, index, leader.peers[id].match)
		require.EqualValues(t, 1, network.nodes[id].hard.Commit)
	}
	require.EqualValues(t, 1, leader.hard.Commit, "Leader 与两个 Learner 不构成投票多数派")
	delete(network.blocked, 2)
	out, err = leader.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.Equal(t, index, leader.hard.Commit)
	peers, err := leader.Peers()
	require.NoError(t, err)
	require.Equal(t, RaftPeerStatus{ID: 4, Match: index, Learner: true}, peers[2])
	network.nodes[4], err = newRaftNode(network.disks[4])
	require.NoError(t, err)
	require.Zero(t, network.nodes[4].hard.Vote)
	network.blocked[4], network.blocked[5] = true, true
	index, out, err = leader.Propose([]byte("voters-only"))
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	require.Equal(t, index, leader.hard.Commit, "Learner 不可达不改变投票多数派")
	clear(network.blocked)
	out, err = leader.Heartbeat()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	for _, id := range []uint64{4, 5} {
		require.Equal(t, index, network.nodes[id].hard.Commit)
	}
}

func TestRaftLearner_RejectsLeaderMessagesAndSnapshot(t *testing.T) {
	network, sender, receiver, budget := transferConfigurationFixture(t, 0, SnapshotTransferLimits{}, []uint64{1, 2}, []uint64{3})
	leader := network.nodes[1]
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftAppendRequest, RaftReadRequest} {
		message := network.nodes[3].message(kind, 1, 1, 0, 0)
		message.Term = 99
		if kind == RaftVoteRequest {
			message.Request = 0
		} else if kind == RaftReadRequest {
			message.Index = 1
		}
		require.True(t, validRaftMessage(message))
		_, err := leader.Step(message)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Equal(t, RaftLeader, leader.role)
		require.EqualValues(t, 1, leader.hard.Term)
	}
	now := time.Now()
	frame, err := sender.Send(3, now)
	require.NoError(t, err)
	packet := decodeTransferFrame(t, frame)
	usage := budget.Usage()
	packet.ID.From, packet.ID.To, packet.ID.Term = 3, 1, 99
	require.True(t, packet.valid())
	ack, _, err := sender.Step(packet, now)
	require.ErrorIs(t, err, ErrInvalidSnapshotPacket)
	require.Nil(t, ack)
	require.Equal(t, usage, budget.Usage())
	require.Equal(t, RaftLeader, leader.role)
	// 原始合法块仍可接收，证明拒绝没有破坏后续追赶。
	packet = decodeTransferFrame(t, frame)
	ack, _, err = receiver.Step(packet, now)
	require.NoError(t, err)
	require.NotNil(t, ack)
	frame.Release()
	ack.Release()
	sender.Close()
	receiver.Close()
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}
