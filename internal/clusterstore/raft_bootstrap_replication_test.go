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

func publishBootstrapReplicas(t testing.TB, node *RaftNode, store *Store) {
	t.Helper()
	targets, err := node.prepareBootstrapReplicas(store)
	require.NoError(t, err)
	node.publishBootstrapReplicas(targets)
}

func drainBootstrapReplication(t testing.TB, nodes map[uint64]*RaftNode, queue []RaftMessage) {
	t.Helper()
	for count := 0; len(queue) != 0; count++ {
		require.Less(t, count, 10000)
		message := queue[0]
		queue = queue[1:]
		node := nodes[message.To]
		hard, role := node.hard, node.role
		out, err := node.Step(message)
		if err != nil {
			require.ErrorIs(t, err, ErrInvalidRaftMessage, "%+v", message)
			require.True(t, node.bootstrapReplica(message.From), "%+v", message)
			require.Equal(t, hard, node.hard)
			require.Equal(t, role, node.role)
		}
		queue = append(queue, out...)
	}
}

func TestRaftBootstrapReplication_LogAndRestart(t *testing.T) {
	source, store, config := bootstrapSource(t)
	publishBootstrapReplicas(t, source, store)
	require.Equal(t, []uint64{1}, source.members)
	require.Equal(t, []uint64{1, 4}, source.targets)
	require.False(t, source.member(4))
	require.False(t, source.supportsConfiguration([]uint64{1}, []uint64{4}))
	path := filepath.Join(t.TempDir(), "replica.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	replica, err := NewRaftNode(storage)
	require.NoError(t, err)
	nodes := map[uint64]*RaftNode{1: source, 4: replica}
	for round := range 2 {
		out, err := source.Heartbeat()
		require.NoError(t, err)
		drainBootstrapReplication(t, nodes, out)
		require.Equal(t, source.hard.Commit, replica.hard.Commit)
		require.Equal(t, source.hard.Commit, source.peers[4].match)
		status, err := replica.Status()
		require.NoError(t, err)
		require.True(t, status.Bootstrapping)
		require.False(t, status.Learner)
		require.Zero(t, replica.hard.Vote)
		peers, err := source.Peers()
		require.NoError(t, err)
		require.Len(t, peers, 1)
		require.True(t, peers[0].Bootstrapping)
		require.False(t, peers[0].Learner)
		require.NoError(t, storage.Close())
		storage, err = OpenRaftStorage(path, config)
		require.NoError(t, err)
		replica, err = NewRaftNode(storage)
		require.NoError(t, err)
		nodes[4] = replica
		proposeCommand(t, source, Command{Operation: Put, Key: fmt.Sprint(round), Value: []byte("value")})
	}
	// 原 Leader 重建后从已提交状态机恢复目标，但不沿用旧进程的确认位置。
	restarted, err := newRaftNode(source.storage)
	require.NoError(t, err)
	store, err = replayRaftStore(restarted, &Store{}, nil)
	require.NoError(t, err)
	publishBootstrapReplicas(t, restarted, store)
	require.Empty(t, restarted.peers)
	nodes[1] = restarted
	out, err := restarted.Campaign()
	require.NoError(t, err)
	require.Zero(t, restarted.peers[4].match)
	drainBootstrapReplication(t, nodes, out)
	require.Equal(t, restarted.hard.Commit, replica.hard.Commit)
	require.Equal(t, restarted.hard.Commit, restarted.peers[4].match)
}

func TestRaftBootstrapReplication_ResponseBoundary(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	publishBootstrapReplicas(t, source, store)
	out, err := source.Heartbeat()
	require.NoError(t, err)
	require.Len(t, out, 1)
	request := out[0]
	response := RaftMessage{Cluster: source.cluster, Type: RaftAppendResponse, From: 4, To: 1, Term: source.hard.Term, Request: request.Request, Index: request.Index, Match: request.Index + uint64(len(request.Entries))}
	require.True(t, source.validMessage(response))
	for _, mutate := range []func(*RaftMessage){
		func(m *RaftMessage) { m.Term++ },
		func(m *RaftMessage) { m.Request++ },
		func(m *RaftMessage) { m.Index++ },
		func(m *RaftMessage) { m.Match++ },
		func(m *RaftMessage) { m.From = 5 },
		func(m *RaftMessage) { m.Cluster[0] ^= 1 },
		func(m *RaftMessage) { m.Type, m.Request, m.Index, m.Match = RaftVoteResponse, 0, 0, 0 },
		func(m *RaftMessage) { m.Type, m.Index, m.Match = RaftReadResponse, 1, 0 },
		func(m *RaftMessage) { m.Type, m.Index, m.Match = RaftAppendRequest, 0, 0 },
	} {
		message := response
		mutate(&message)
		require.True(t, validRaftMessage(message), "先证明通用消息格式合法")
		hard, role, peer := source.hard, source.role, *source.peers[4]
		_, err := source.Step(message)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Equal(t, hard, source.hard)
		require.Equal(t, role, source.role)
		require.Equal(t, peer, *source.peers[4])
		require.Zero(t, source.termHint)
	}
	_, err = source.Step(response)
	require.NoError(t, err)
	_, err = source.Step(response)
	require.ErrorIs(t, err, ErrInvalidRaftMessage, "已完成批次的重复响应不重新接纳")
}

func TestRaftBootstrapReplication_MajorityAndNewLeader(t *testing.T) {
	initial := RaftConfig{GroupID: "bootstrap-majority", Voters: []uint64{1, 2, 3}, Registration: []RegisteredMember{{ID: 1, Address: "a:9101"}, {ID: 2, Address: "b:9102"}, {ID: 3, Address: "c:9103"}}}
	nodes := make(map[uint64]*RaftNode)
	for id := uint64(1); id <= 3; id++ {
		config := initial
		config.NodeID = id
		node, err := newRaftNode(&memoryRaftStorage{config: config})
		require.NoError(t, err)
		nodes[id] = node
	}
	out, err := nodes[1].Campaign()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	members := append(append([]RegisteredMember(nil), initial.Registration...), RegisteredMember{ID: 4, Address: "d:9104"})
	command := memberRegistration(t, 0, members...)
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	_, out, err = nodes[1].Propose(data)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	stores := make(map[uint64]*Store)
	for id, node := range nodes {
		stores[id], err = replayRaftStore(node, &Store{}, nil)
		require.NoError(t, err)
		publishBootstrapReplicas(t, node, stores[id])
	}
	config, err := stores[1].PrepareRaftBootstrap(nodes[1].config, 4)
	require.NoError(t, err)
	nodes[4], err = newRaftNode(&memoryRaftStorage{config: config})
	require.NoError(t, err)
	before := nodes[1].hard.Commit
	data, err = EncodeCommand(Command{Operation: Put, Key: "pending", Value: []byte("value")})
	require.NoError(t, err)
	index, out, err := nodes[1].Propose(data)
	require.NoError(t, err)
	// 隔离原组的另外两个投票成员，只有待接纳副本可应答。
	var isolated []RaftMessage
	for _, message := range out {
		if message.To == 4 {
			isolated = append(isolated, message)
		}
	}
	drainBootstrapReplication(t, nodes, isolated)
	require.Equal(t, index, nodes[1].peers[4].match)
	require.Equal(t, before, nodes[1].hard.Commit, "待接纳确认不能补足多数派")
	out, err = nodes[1].beginRead()
	require.NoError(t, err)
	for _, message := range out {
		require.NotEqualValues(t, 4, message.To)
	}
	require.False(t, nodes[1].read.ready)
	// 恢复原组后提交，再隔离旧 Leader，由已恢复登记的第二个节点竞选。
	out, err = nodes[1].Heartbeat()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	out, err = nodes[2].Campaign()
	require.NoError(t, err)
	delete(nodes, 1)
	var queue []RaftMessage
	for _, message := range out {
		if message.To != 1 {
			queue = append(queue, message)
		}
	}
	for count := 0; len(queue) != 0; count++ {
		require.Less(t, count, 10000)
		message := queue[0]
		queue = queue[1:]
		if message.To == 1 {
			continue
		}
		out, err = nodes[message.To].Step(message)
		if err != nil {
			require.ErrorIs(t, err, ErrInvalidRaftMessage, "%+v", message)
			require.EqualValues(t, 4, message.From)
		}
		queue = append(queue, out...)
	}
	require.Equal(t, RaftLeader, nodes[2].role)
	require.Equal(t, nodes[2].hard.Commit, nodes[4].hard.Commit)
	require.Equal(t, nodes[2].hard.Commit, nodes[2].peers[4].match)
	require.Zero(t, nodes[4].hard.Vote)
}

func TestRaftBootstrapReplication_SnapshotSessionBoundary(t *testing.T) {
	source, store, config := bootstrapSource(t)
	proposeCommand(t, source, Command{Operation: Put, Key: "large", Value: bytes.Repeat([]byte("v"), maxValueBytes)})
	store, err := replayRaftStore(source, store, nil)
	require.NoError(t, err)
	require.NoError(t, source.Compact(store.Snapshot()))
	publishBootstrapReplicas(t, source, store)
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "replica.wal"), config)
	require.NoError(t, err)
	defer storage.Close()
	replica, err := NewRaftNode(storage)
	require.NoError(t, err)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	sender, err := NewRaftSnapshotTransfer(source, budget)
	require.NoError(t, err)
	defer sender.Close()
	receiver, err := NewRaftSnapshotTransfer(replica, budget)
	require.NoError(t, err)
	defer receiver.Close()
	out, err := source.Heartbeat()
	require.NoError(t, err)
	require.Empty(t, out)
	frame, err := sender.Send(4, time.Now())
	require.NoError(t, err)
	for count := 0; frame != nil; count++ {
		require.Less(t, count, 30)
		packet := decodeTransferFrame(t, frame)
		ack, _, err := receiver.Step(packet, time.Now())
		require.NoError(t, err)
		frame.Release()
		response := decodeTransferFrame(t, ack)
		for _, mutate := range []func(*SnapshotPacket){
			func(p *SnapshotPacket) { p.ReceiverTerm++ },
			func(p *SnapshotPacket) { p.ID.Session[0] ^= 1 },
			func(p *SnapshotPacket) { p.ID.Request++ },
		} {
			invalid := response
			mutate(&invalid)
			require.True(t, invalid.valid())
			hard, role, usage := source.hard, source.role, budget.Usage()
			_, _, err := sender.Step(invalid, time.Now())
			require.ErrorIs(t, err, ErrInvalidSnapshotPacket)
			require.Equal(t, hard, source.hard)
			require.Equal(t, role, source.role)
			require.Equal(t, usage, budget.Usage())
		}
		if !response.Done {
			require.Zero(t, source.peers[4].match)
			require.Zero(t, replica.hard.Commit)
		}
		frame, out, err = sender.Step(response, time.Now())
		require.NoError(t, err)
		ack.Release()
		drainBootstrapReplication(t, map[uint64]*RaftNode{1: source, 4: replica}, out)
	}
	require.Equal(t, source.hard.Commit, replica.hard.Commit)
	require.Equal(t, source.hard.Commit, source.peers[4].match)
	require.Zero(t, budget.Usage())
	restored, err := replayRaftStore(replica, &Store{}, nil)
	require.NoError(t, err)
	record, exists := restored.Get("large")
	require.True(t, exists)
	require.Equal(t, bytes.Repeat([]byte("v"), maxValueBytes), record.Value)
	require.Zero(t, replica.hard.Vote)
}

func TestRaftBootstrapReplication_ReservesOriginalGroupWrites(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	publishBootstrapReplicas(t, source, store)
	driver := &RaftActor{node: source, opts: RaftActorOptions{MaxPendingBytes: 2 * maxRaftPacketBytes}, pendingBytes: maxRaftPacketBytes, bootstrapBytes: maxRaftPacketBytes}
	require.False(t, driver.admitWrite(4, 1))
	require.True(t, driver.admitWrite(2, maxRaftPacketBytes))
	driver.opts.MaxPendingBytes, driver.pendingBytes, driver.bootstrapBytes = maxRaftPacketBytes, 0, 0
	require.False(t, driver.admitWrite(4, 1))
	require.True(t, driver.admitWrite(2, maxRaftPacketBytes))
}

func TestRaftBootstrapReplication_OnlyAppliedRegistration(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	before := source.hard
	source.hard.Commit = store.Index() - 1
	_, err := source.prepareBootstrapReplicas(store)
	require.ErrorIs(t, err, ErrInvalidRaftBootstrap)
	require.Empty(t, source.bootstrap)
	require.Equal(t, []uint64{1}, source.targets)
	source.hard = before
	var empty Store
	_, err = source.prepareBootstrapReplicas(&empty)
	require.ErrorIs(t, err, ErrInvalidRaftBootstrap)
	wrong := source.config
	wrong.Registration = []RegisteredMember{{ID: 1, Address: "wrong:9101"}}
	source.config = wrong
	_, err = source.prepareBootstrapReplicas(store)
	require.ErrorIs(t, err, ErrRaftIdentity)
}

func TestRaftBootstrapReplication_RemovedOriginalMemberStaysRemoved(t *testing.T) {
	config := RaftConfig{GroupID: "removed-bootstrap", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2}, Registration: []RegisteredMember{{ID: 1, Address: "a:9101"}, {ID: 2, Address: "b:9102"}}}
	config, err := normalizeRaftConfig(config)
	require.NoError(t, err)
	source, err := newRaftNode(&memoryRaftStorage{config: config})
	require.NoError(t, err)
	_, err = source.Campaign()
	require.NoError(t, err)
	command := memberRegistration(t, 0, config.Registration[0], config.Registration[1], RegisteredMember{ID: 3, Address: "c:9103"})
	proposeCommand(t, source, command)
	_, _, err = source.proposeConfiguration([]uint64{1}, nil)
	require.NoError(t, err)
	_, _, err = source.completeConfiguration()
	require.NoError(t, err)
	store, err := replayRaftStore(source, &Store{}, nil)
	require.NoError(t, err)
	publishBootstrapReplicas(t, source, store)
	require.False(t, source.member(2))
	require.False(t, source.bootstrapReplica(2))
	require.Nil(t, source.peers[2])
	require.Equal(t, []uint64{1, 3}, source.targets)
}

func TestRaftBootstrapReplication_WALConfirmationBoundary(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			source, store, config := bootstrapSource(t)
			publishBootstrapReplicas(t, source, store)
			storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "replica.wal"), config)
			require.NoError(t, err)
			defer storage.Close()
			replica, err := NewRaftNode(storage)
			require.NoError(t, err)
			out, err := source.Heartbeat()
			require.NoError(t, err)
			require.Len(t, out, 1)
			if fail {
				storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
			}
			incoming, err := replica.prepareIncoming(out[0])
			require.NoError(t, err)
			out, err = replica.advanceIncoming(incoming)
			require.ErrorIs(t, err, ErrRaftStorageBusy)
			require.Empty(t, out)
			incoming.persist()
			require.Zero(t, replica.hard.Commit, "Sync 返回不等于发布完成")
			require.Zero(t, source.peers[4].match)
			out, err = replica.advanceIncoming(incoming)
			if fail {
				require.Error(t, err)
				require.Empty(t, out)
				require.NotNil(t, replica.failed)
				require.Zero(t, source.peers[4].match)
				return
			}
			require.NoError(t, err)
			drainBootstrapReplication(t, map[uint64]*RaftNode{1: source, 4: replica}, out)
			require.Equal(t, source.hard.Commit, source.peers[4].match)
		})
	}
}

func TestRaftBootstrapReplication_CompactedReplicaWithLostConfirmation(t *testing.T) {
	source, store, config := bootstrapSource(t)
	publishBootstrapReplicas(t, source, store)
	path := filepath.Join(t.TempDir(), "replica.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	replica, err := NewRaftNode(storage)
	require.NoError(t, err)
	out, err := source.Heartbeat()
	require.NoError(t, err)
	_, err = replica.Step(out[0]) // 持久化成功但确认丢失，Leader 仍重发从0开始的批次。
	require.NoError(t, err)
	require.Zero(t, source.peers[4].match)
	require.NoError(t, replica.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	replica, err = NewRaftNode(storage)
	require.NoError(t, err)
	response, err := replica.Step(out[0])
	require.NoError(t, err)
	require.True(t, response[0].Reject)
	require.Equal(t, source.hard.Commit+1, response[0].Hint)
	probe, err := source.Step(response[0])
	require.NoError(t, err)
	require.Zero(t, source.peers[4].match, "向前提示不能代替持久化确认")
	require.Len(t, probe, 1)
	require.Equal(t, source.hard.Commit, probe[0].Index)
	drainBootstrapReplication(t, map[uint64]*RaftNode{1: source, 4: replica}, probe)
	require.Equal(t, source.hard.Commit, source.peers[4].match)
}

func TestRaftBootstrapReplication_SnapshotSenderRestart(t *testing.T) {
	source, store, config := bootstrapSource(t)
	proposeCommand(t, source, Command{Operation: Put, Key: "large", Value: bytes.Repeat([]byte("v"), maxValueBytes)})
	store, err := replayRaftStore(source, store, nil)
	require.NoError(t, err)
	require.NoError(t, source.Compact(store.Snapshot()))
	publishBootstrapReplicas(t, source, store)
	replica, err := newRaftNode(&memoryRaftStorage{config: config})
	require.NoError(t, err)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	sender, err := NewRaftSnapshotTransfer(source, budget)
	require.NoError(t, err)
	receiver, err := NewRaftSnapshotTransfer(replica, budget)
	require.NoError(t, err)
	defer receiver.Close()
	_, err = source.Heartbeat()
	require.NoError(t, err)
	frame, err := sender.Send(4, time.Now())
	require.NoError(t, err)
	ack, _, err := receiver.Step(decodeTransferFrame(t, frame), time.Now())
	require.NoError(t, err)
	frame.Release()
	old := decodeTransferFrame(t, ack)
	ack.Release()
	require.False(t, old.Done)
	sender.Close()
	// 发送端重建，依据已提交快照恢复目标，重新竞选并创建独立会话。
	source, err = newRaftNode(source.storage)
	require.NoError(t, err)
	publishBootstrapReplicas(t, source, store)
	_, err = source.Campaign()
	require.NoError(t, err)
	sender, err = NewRaftSnapshotTransfer(source, budget)
	require.NoError(t, err)
	defer sender.Close()
	frame, err = sender.Send(4, time.Now())
	require.NoError(t, err)
	_, _, err = sender.Step(old, time.Now())
	require.ErrorIs(t, err, ErrInvalidSnapshotPacket)
	require.Zero(t, source.peers[4].match)
	for count := 0; frame != nil; count++ {
		require.Less(t, count, 30)
		ack, _, err = receiver.Step(decodeTransferFrame(t, frame), time.Now())
		require.NoError(t, err)
		frame.Release()
		var out []RaftMessage
		frame, out, err = sender.Step(decodeTransferFrame(t, ack), time.Now())
		require.NoError(t, err)
		ack.Release()
		drainBootstrapReplication(t, map[uint64]*RaftNode{1: source, 4: replica}, out)
	}
	require.Equal(t, source.hard.Commit, replica.hard.Commit)
	require.Equal(t, source.hard.Commit, source.peers[4].match)
	require.Zero(t, budget.Usage())
}

func TestRaftBootstrapReplication_BroadcastBoundAndRotation(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	members := append([]RegisteredMember(nil), source.config.Registration...)
	for id := uint64(2); id <= maxRaftMembers; id++ {
		address := fmt.Sprintf("node-%d:9101", id)
		if id == 4 {
			address = "node-d:9104"
		}
		members = append(members, RegisteredMember{ID: id, Address: address})
	}
	record := store.records[memberRegistrationKey]
	proposeCommand(t, source, memberRegistration(t, record.Revision, members...))
	store, err := replayRaftStore(source, store, nil)
	require.NoError(t, err)
	publishBootstrapReplicas(t, source, store)
	require.Len(t, source.peers, maxRaftMembers-1)
	seen := make(map[uint64]bool)
	var first RaftMessage
	for round := range maxRaftMembers {
		out, err := source.Heartbeat()
		require.NoError(t, err)
		require.Len(t, out, 1, "待接纳负载在构造时有界，不先为整表复制再丢弃")
		if round == 0 {
			first = out[0]
		}
		if round < maxRaftMembers-1 {
			require.False(t, seen[out[0].To])
			seen[out[0].To] = true
		} else {
			require.Equal(t, first, out[0], "轮转后重发仍保持在途批次身份")
		}
	}
	require.Len(t, seen, maxRaftMembers-1, "全部不可达目标也应各有一次发送机会")
}

// BenchmarkRaftBootstrapReplication_Prepare 测量完整已应用登记的校验和目标准备，不包含路由、I/O 或加入。
func BenchmarkRaftBootstrapReplication_Prepare(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			config := RaftConfig{GroupID: "bootstrap-replication-bench", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-1:9101"}}}
			members := append([]RegisteredMember(nil), config.Registration...)
			for id := 2; id <= count; id++ {
				members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
			}
			node, err := newRaftNode(&memoryRaftStorage{config: config})
			require.NoError(b, err)
			_, err = node.Campaign()
			require.NoError(b, err)
			proposeCommand(b, node, memberRegistration(b, 0, members...))
			store, err := replayRaftStore(node, &Store{}, nil)
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				targets, err := node.prepareBootstrapReplicas(store)
				if err != nil || len(targets) != count-1 {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkRaftBootstrapReplication_WAL 包含64字节日志的提交、待接纳副本保存与确认，两份WAL均实际Sync。
// 不包含Actor、网络或业务应用；身份准备在计时前完成，不能表示节点加入延迟。
func BenchmarkRaftBootstrapReplication_WAL(b *testing.B) {
	seed, store, config := bootstrapSource(b)
	sourceDisk, err := CreateRaftStorage(filepath.Join(b.TempDir(), "source.wal"), seed.config)
	require.NoError(b, err)
	defer sourceDisk.Close()
	entries, err := seed.Committed(0)
	require.NoError(b, err)
	require.NoError(b, sourceDisk.Save(RaftUpdate{HardState: seed.hard, Entries: entries}))
	source, err := NewRaftNode(sourceDisk)
	require.NoError(b, err)
	publishBootstrapReplicas(b, source, store)
	replicaDisk, err := CreateRaftStorage(filepath.Join(b.TempDir(), "replica.wal"), config)
	require.NoError(b, err)
	defer replicaDisk.Close()
	replica, err := NewRaftNode(replicaDisk)
	require.NoError(b, err)
	nodes := map[uint64]*RaftNode{1: source, 4: replica}
	drain := func(messages []RaftMessage) {
		for len(messages) != 0 {
			message := messages[0]
			messages = messages[1:]
			out, err := nodes[message.To].Step(message)
			if err != nil {
				b.Fatal(err)
			}
			messages = append(messages, out...)
		}
	}
	out, err := source.Campaign()
	require.NoError(b, err)
	drain(out)
	payload := make([]byte, 64)
	b.ReportAllocs()
	for b.Loop() {
		index, out, err := source.Propose(payload)
		if err != nil {
			b.Fatal(err)
		}
		drain(out)
		if source.hard.Commit != index || replica.hard.Commit != index || source.peers[4].match != index || replica.hard.Vote != 0 {
			b.Fatal("待接纳副本未完整保存和确认日志")
		}
		if index%1024 == 0 {
			b.StopTimer()
			// 保留真实引导登记；普通计时负载不作业务解码，维护快照以空记录推进。
			for store.Index() < index {
				if _, err := store.Apply(store.Index()+1, Command{}); err != nil {
					b.Fatal(err)
				}
			}
			for _, node := range nodes {
				if err := node.Compact(store.Snapshot()); err != nil {
					b.Fatal(err)
				}
			}
			b.StartTimer()
		}
	}
}
