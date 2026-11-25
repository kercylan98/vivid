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

func TestRaftConfigurationCatchup_PromotedLeader(t *testing.T) {
	for _, prefix := range []int{0, 1, 15} {
		for _, conflict := range []bool{false, true} {
			t.Run(fmt.Sprintf("prefix=%d/conflict=%t", prefix, conflict), func(t *testing.T) {
				network := newRaftConfigurationNetwork(t, []uint64{1, 2, 3}, []uint64{4, 5})
				network.blocked[3] = prefix == 0
				network.campaign(t, 1)
				network.drain(t)
				leader := network.nodes[1]
				for i := 1; i < prefix; i++ {
					_, out, err := leader.Propose([]byte("prefix"))
					require.NoError(t, err)
					network.queue = out
					network.drain(t)
				}
				network.blocked[3] = true
				if conflict {
					lagging := network.nodes[3]
					index, err := lagging.storage.LastIndex()
					require.NoError(t, err)
					term, err := lagging.storage.Term(index)
					require.NoError(t, err)
					_, err = lagging.Step(RaftMessage{Cluster: leader.cluster, Type: RaftAppendRequest, From: 2, To: 3, Term: 2, Request: 1,
						Index: index, LogTerm: term, Entries: []RaftEntry{{Index: index + 1, Term: 2, Data: []byte("divergent")}}})
					require.NoError(t, err)
				}
				// 晋升配置之前隔着两个以上的普通复制批次，不能依赖单包携带配置。
				for range maxRaftMessageEntries*2 + 3 {
					_, out, err := leader.Propose([]byte("before-promotion"))
					require.NoError(t, err)
					network.queue = out
					network.drain(t)
				}
				_, out, err := leader.proposeConfiguration([]uint64{1, 4, 5}, []uint64{2, 3})
				require.NoError(t, err)
				network.queue = out
				network.drain(t)
				_, out, err = leader.completeConfiguration()
				require.NoError(t, err)
				network.queue = out
				network.drain(t)
				require.Nil(t, network.nodes[3].configuration)
				// 先丢弃一次竞选请求，再以更高任期覆盖旧冲突后缀。
				_, err = network.nodes[4].Campaign()
				require.NoError(t, err)
				network.campaign(t, 4)
				network.drain(t)
				leader = network.nodes[4]
				require.Equal(t, RaftLeader, leader.role)
				delete(network.blocked, 3)
				out, err = leader.Heartbeat()
				require.NoError(t, err)
				network.queue = out
				network.drain(t)
				index, out, err := leader.Propose([]byte("after-recovery"))
				require.NoError(t, err)
				network.queue = out
				network.drain(t)
				for id, node := range network.nodes {
					require.Equal(t, index, node.hard.Commit, "node %d", id)
					require.EqualValues(t, 2, node.configurationVersion())
					require.Equal(t, []uint64{1, 4, 5}, node.quorum().incoming)
					require.Empty(t, node.quorum().outgoing)
				}
			})
		}
	}
}

func TestRaftConfigurationCatchup_PersistenceObservation(t *testing.T) {
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "pending.wal"), RaftConfig{GroupID: "pending", NodeID: 1, Voters: []uint64{1, 2}, Learners: []uint64{3}})
	require.NoError(t, err)
	defer storage.Close()
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	election, err := node.prepareCampaign()
	require.NoError(t, err)
	message := RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 3, To: 1, Term: 99, Request: 1}
	require.True(t, node.observePersistence(message))
	require.True(t, election.revoked)
	require.EqualValues(t, 99, node.termHint)
	require.Zero(t, node.hard.Term)
	require.False(t, node.quorum().voter(3))
	require.NoError(t, election.persist())
	out, err := node.advanceElection(election)
	require.NoError(t, err)
	require.Empty(t, out)
	require.Equal(t, RaftFollower, node.role)
	require.EqualValues(t, 1, node.hard.Term)
	// 普通前缀只对齐任期与日志，不把发送方晋升为投票成员。
	incoming, err := node.prepareIncoming(message)
	require.NoError(t, err)
	require.NoError(t, incoming.persist())
	out, err = node.advanceIncoming(incoming)
	require.NoError(t, err)
	require.False(t, out[0].Reject)
	require.EqualValues(t, 99, node.hard.Term)
	require.Zero(t, node.hard.Vote)
	require.False(t, node.quorum().voter(3))
	for _, kind := range []RaftMessageType{RaftVoteResponse, RaftReadRequest, RaftReadResponse} {
		invalid := message
		invalid.Type, invalid.Index = kind, 1
		if kind == RaftVoteRequest || kind == RaftVoteResponse {
			invalid.Request, invalid.Index = 0, 0
		}
		require.True(t, validRaftMessage(invalid))
		require.False(t, node.validMessage(invalid))
	}
}

func TestRaftConfigurationCatchup_SaveFailure(t *testing.T) {
	config := RaftConfig{GroupID: "failure", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2}}
	path := filepath.Join(t.TempDir(), "incoming.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	data, err := encodeRaftConfigurationChange(config, []uint64{1, 2}, nil)
	require.NoError(t, err)
	incoming, err := node.prepareIncoming(RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 2, To: 1, Term: 1, Request: 1,
		Entries: []RaftEntry{{Index: 1, Term: 1, Type: RaftEntryConfiguration, Data: data}}})
	require.NoError(t, err)
	storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
	require.ErrorIs(t, incoming.persist(), io.ErrUnexpectedEOF)
	out, err := node.advanceIncoming(incoming)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Empty(t, out)
	require.Nil(t, node.configuration)
	require.Nil(t, storage.state.configuration)
	require.Zero(t, node.hard.Term)
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	require.True(t, node.quorum().voter(2), "Sync 失败不能排除完整日志在恢复后存在")
	require.NotEmpty(t, node.quorum().outgoing)
}

func TestRaftConfigurationCatchup_WALBatches(t *testing.T) {
	network := knownConfigurationNetwork(t)
	network.blocked[3] = true
	leader := network.nodes[1]
	for range maxRaftMessageEntries*2 + 3 {
		_, out, err := leader.Propose([]byte("ordinary"))
		require.NoError(t, err)
		network.queue = out
		network.drain(t)
	}
	_, out, err := leader.proposeConfiguration([]uint64{1, 4, 5}, []uint64{2, 3})
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, out, err = leader.completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	network.campaign(t, 4)
	network.drain(t)
	leader = network.nodes[4]
	require.Equal(t, RaftLeader, leader.role)
	config := network.nodes[3].config
	path := filepath.Join(t.TempDir(), "catchup.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	var index, term uint64
	var batches int
	for index < leader.hard.Commit {
		packet := RaftMessage{Cluster: leader.cluster, Type: RaftAppendRequest, From: 4, To: 3, Term: leader.hard.Term,
			Request: index + 1, Index: index, LogTerm: term, Commit: leader.hard.Commit}
		configuration := false
		for next := index + 1; next <= min(index+maxRaftMessageEntries, leader.hard.Commit); next++ {
			entry, err := leader.storage.Entry(next)
			require.NoError(t, err)
			packet.Entries = append(packet.Entries, entry)
			configuration = configuration || entry.Type != RaftEntryNormal
		}
		data, err := EncodeRaftPacket(packet)
		require.NoError(t, err)
		packet, err = DecodeRaftPacket(data)
		require.NoError(t, err)
		hard := node.hard
		incoming, err := node.prepareIncoming(packet)
		require.NoError(t, err)
		require.Equal(t, hard, node.hard)
		require.False(t, node.quorum().voter(4))
		if configuration {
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
			require.Nil(t, node.configuration)
			require.Nil(t, storage.state.configuration)
			require.Equal(t, hard, node.hard)
			out, err := node.advanceIncoming(incoming)
			require.ErrorIs(t, err, ErrRaftStorageBusy)
			require.Empty(t, out, "Sync 阻塞期间不得发送确认")
			close(gate.resume)
			waitStorageSave(t, done)
			require.NoError(t, persistErr)
		} else {
			require.NoError(t, incoming.persist())
		}
		require.Nil(t, node.configuration, "Sync 完成仍须等待发布")
		require.False(t, node.quorum().voter(4))
		out, err := node.advanceIncoming(incoming)
		require.NoError(t, err)
		require.Len(t, out, 1)
		require.False(t, out[0].Reject)
		index = out[0].Match
		term, err = storage.Term(index)
		require.NoError(t, err)
		batches++
	}
	require.GreaterOrEqual(t, batches, 3)
	require.EqualValues(t, 2, node.configurationVersion())
	require.True(t, node.quorum().voter(4))
	require.Empty(t, node.quorum().outgoing)
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	require.Equal(t, leader.hard.Commit, node.hard.Commit)
	expectedConfiguration := *leader.configuration
	expectedConfiguration.stable.NodeID = config.NodeID
	require.Equal(t, &expectedConfiguration, node.configuration)
	for next := uint64(1); next <= index; next++ {
		expected, err := leader.storage.Entry(next)
		require.NoError(t, err)
		actual, err := storage.Entry(next)
		require.NoError(t, err)
		require.Equal(t, expected.Index, actual.Index)
		require.Equal(t, expected.Term, actual.Term)
		require.Equal(t, expected.Type, actual.Type)
		require.True(t, bytes.Equal(expected.Data, actual.Data))
	}
}

func TestRaftConfigurationCatchup_RejectsUnregisteredSender(t *testing.T) {
	network := knownConfigurationNetwork(t)
	_, out, err := network.nodes[1].proposeConfiguration([]uint64{1, 2, 3}, []uint64{4})
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, out, err = network.nodes[1].completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	node := network.nodes[1]
	for _, mutate := range []func(*RaftMessage){
		func(m *RaftMessage) { m.From = 5 }, // 已登记但已移除。
		func(m *RaftMessage) { m.From = 99 },
		func(m *RaftMessage) { m.Cluster[0] ^= 1 },
	} {
		message := RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: 4, To: 1, Term: 99, Request: 1}
		mutate(&message)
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

func TestRaftConfigurationCatchup_DriverRejectsUnregisteredSender(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftAppendRequest, RaftVoteRequest} {
		for _, mode := range []string{"receive", "operation", "busy"} {
			t.Run(fmt.Sprintf("kind=%d/%s", kind, mode), func(t *testing.T) {
				driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1, 2}, []uint64{3})
				if mode == "busy" {
					ctx.message = incomingWire(t, driver, RaftVoteRequest)
					driver.OnReceive(ctx)
					waitStorageSave(t, gate.entered)
				}
				packet := RaftMessage{Cluster: driver.node.cluster, Type: RaftAppendRequest, From: 4, To: 1, Term: 100, Request: 1, Index: 1, LogTerm: 1}
				if kind == RaftVoteRequest {
					packet.Type, packet.Request = kind, 0
				}
				require.True(t, validRaftMessage(packet))
				require.False(t, driver.node.validMessage(packet))
				driver.opts.Routes[4] = &proposalRouteRef{id: 4}
				data, err := EncodeRaftPacket(packet)
				require.NoError(t, err)
				ctx.sender = &proposalRouteRef{id: 4}
				hard, role, hint := driver.node.hard, driver.node.role, driver.node.termHint
				if mode == "receive" {
					driver.receive(ctx, data, time.Now())
				} else {
					ctx.message = &RaftWire{Data: data}
					driver.OnReceive(ctx)
				}
				require.Equal(t, hard, driver.node.hard)
				require.Equal(t, role, driver.node.role)
				require.Equal(t, hint, driver.node.termHint)
				require.Empty(t, ctx.system.box.replies)
				if mode == "busy" {
					close(gate.resume)
					receiveOperation(t, driver, ctx)
					response, err := DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
					require.NoError(t, err)
					require.False(t, response.Reject, "被拒绝请求不得撤销原授票")
					require.EqualValues(t, 4, driver.node.hard.Term)
				}
			})
		}
	}
}
