package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func confirmationFixture(t testing.TB) (*RaftActor, *RaftActor, *operationTestContext, *operationTestContext) {
	t.Helper()
	source, store, config := bootstrapSource(t)
	command, err := store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	proposeCommand(t, source, command)
	store, err = replayRaftStore(source, store, nil)
	require.NoError(t, err)
	publishBootstrapReplicas(t, source, store)
	replica, err := newRaftNode(&memoryRaftStorage{config: config})
	require.NoError(t, err)
	out, err := source.Heartbeat()
	require.NoError(t, err)
	drainBootstrapReplication(t, map[uint64]*RaftNode{1: source, 4: replica}, out)
	restored, err := replayRaftStore(replica, &Store{}, nil)
	require.NoError(t, err)
	routes := map[uint64]vivid.ActorRef{1: &registrationRouteRef{address: "node-a:9101", path: "/raft"}, 4: &registrationRouteRef{address: "node-d:9104", path: "/raft"}}
	makeDriver := func(node *RaftNode, store *Store, id uint64) (*RaftActor, *operationTestContext) {
		driver := &RaftActor{node: node, store: store, applied: store.Index(), lifetime: &raftActorLifetime{}, opts: RaftActorOptions{Config: node.config, Routes: routes, MaxPendingBytes: 16 << 20}, pending: make(map[uint64]*raftWrite), readPending: make(map[uint64]*raftWrite)}
		ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 1024)}, notifications: make(chan vivid.Message, 1024)}, self: routes[id], sender: routes[5-id]}
		return driver, ctx
	}
	leader, leaderContext := makeDriver(source, store, 1)
	target, targetContext := makeDriver(replica, restored, 4)
	return leader, target, leaderContext, targetContext
}

func confirmationWire(t testing.TB, ctx *operationTestContext) []byte {
	t.Helper()
	select {
	case envelope := <-ctx.system.box.replies:
		return envelope.Message().(*RaftWire).Data
	default:
		t.Fatal("未发送预留确认包")
		return nil
	}
}

func TestLearnerConfirmation_AppliedBindingAndPermissions(t *testing.T) {
	leader, target, lctx, tctx := confirmationFixture(t)
	hard, role, peer := leader.node.hard, leader.node.role, *leader.node.peers[4]
	leader.confirmLearner(lctx)
	request := confirmationWire(t, lctx)
	packet, err := decodeLearnerConfirmation(request)
	require.NoError(t, err)
	target.receiveLearnerConfirmation(tctx, request)
	response := confirmationWire(t, tctx)
	leader.receiveLearnerConfirmation(lctx, response)
	leader.learnerConfirmation(lctx, 4)
	result := (<-lctx.system.box.replies).Message().(RaftRuntimeLearnerConfirmation)
	require.NoError(t, result.Err)
	require.True(t, result.Confirmed)
	require.EqualValues(t, 3, result.Revision)
	require.Equal(t, target.applied, result.Applied)
	require.Equal(t, packet.term, result.Term)
	require.Equal(t, hard, leader.node.hard)
	require.Equal(t, role, leader.node.role)
	require.Equal(t, peer, *leader.node.peers[4], "应用确认不改复制进度或请求身份")
	require.False(t, leader.node.member(4))
	require.False(t, leader.node.supportsConfiguration([]uint64{1}, []uint64{4}))
	require.Zero(t, target.node.hard.Vote)
	status, err := target.node.Status()
	require.NoError(t, err)
	require.True(t, status.Bootstrapping)
	require.False(t, status.Learner)
	// 本地写出结束仅释放原额度，不能把写出当作远端确认或再次发送。
	write := leader.readPending[4]
	leader.written(lctx, raftWriteDone{lifetime: leader.lifetime, write: write})
	require.Zero(t, leader.pendingBytes)
	require.Zero(t, leader.bootstrapBytes)
	leader.confirmLearner(lctx)
	require.Empty(t, lctx.system.box.replies, "本任已确认的不可变预留不重复询问")
}

func TestLearnerConfirmation_NoApplicationNoResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*RaftActor)
	}{
		{"not applied", func(a *RaftActor) { a.applied-- }},
		{"not committed", func(a *RaftActor) { a.node.hard.Commit-- }},
		{"wrong leader", func(a *RaftActor) { a.node.leader = 9 }},
		{"missing reservation", func(a *RaftActor) { delete(a.store.records, learnerReservationKey(4)) }},
		{"wrong revision", func(a *RaftActor) {
			r := a.store.records[learnerReservationKey(4)]
			r.Revision++
			a.store.records[learnerReservationKey(4)] = r
		}},
		{"wrong address", func(a *RaftActor) { a.node.config.Bootstrap.Address = "wrong:9104" }},
		{"missing registration", func(a *RaftActor) { delete(a.store.records, memberRegistrationKey) }},
		{"bootstrap digest", func(a *RaftActor) { a.node.config.Bootstrap.Digest[0] ^= 1 }},
		{"pending term", func(a *RaftActor) { a.node.termHint = a.node.hard.Term + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader, target, lctx, tctx := confirmationFixture(t)
			leader.confirmLearner(lctx)
			wire := confirmationWire(t, lctx)
			tc.mutate(target)
			hard, role, hint := target.node.hard, target.node.role, target.node.termHint
			target.receiveLearnerConfirmation(tctx, wire)
			require.Empty(t, tctx.system.box.replies)
			require.Equal(t, hard, target.node.hard)
			require.Equal(t, role, target.node.role)
			require.Equal(t, hint, target.node.termHint)
		})
	}
}

func TestLearnerConfirmation_ForeignStaleAndHighTermPackets(t *testing.T) {
	leader, target, lctx, tctx := confirmationFixture(t)
	leader.confirmLearner(lctx)
	wire := confirmationWire(t, lctx)
	request, err := decodeLearnerConfirmation(wire)
	require.NoError(t, err)
	target.receiveLearnerConfirmation(tctx, wire)
	response, err := decodeLearnerConfirmation(confirmationWire(t, tctx))
	require.NoError(t, err)
	for _, mutate := range []func(*learnerConfirmationPacket){
		func(p *learnerConfirmationPacket) { p.group[0] ^= 1 },
		func(p *learnerConfirmationPacket) { p.digest[0] ^= 1 },
		func(p *learnerConfirmationPacket) { p.from = 9 },
		func(p *learnerConfirmationPacket) { p.to = 9 },
		func(p *learnerConfirmationPacket) { p.term++ },
		func(p *learnerConfirmationPacket) { p.request++ },
		func(p *learnerConfirmationPacket) { p.revision-- },
		func(p *learnerConfirmationPacket) { p.applied = ^uint64(0) },
	} {
		p := response
		mutate(&p)
		data, err := encodeLearnerConfirmation(p)
		require.NoError(t, err, "先证明除运行时身份外格式合法")
		hard, role, peer, confirmation := leader.node.hard, leader.node.role, *leader.node.peers[4], leader.learnerConfirmations[4]
		leader.receiveLearnerConfirmation(lctx, data)
		require.Equal(t, hard, leader.node.hard)
		require.Equal(t, role, leader.node.role)
		require.Equal(t, peer, *leader.node.peers[4])
		require.Equal(t, confirmation, leader.learnerConfirmations[4])
		require.Zero(t, leader.node.termHint)
	}
	for _, mutate := range []func(*learnerConfirmationPacket){
		func(p *learnerConfirmationPacket) { p.group[0] ^= 1 },
		func(p *learnerConfirmationPacket) { p.digest[0] ^= 1 },
		func(p *learnerConfirmationPacket) { p.from = 9 },
		func(p *learnerConfirmationPacket) { p.to = 9 },
		func(p *learnerConfirmationPacket) { p.term++ },
		func(p *learnerConfirmationPacket) { p.revision++ },
	} {
		p := request
		mutate(&p)
		data, err := encodeLearnerConfirmation(p)
		require.NoError(t, err)
		hard, hint := target.node.hard, target.node.termHint
		target.receiveLearnerConfirmation(tctx, data)
		require.Empty(t, tctx.system.box.replies)
		require.Equal(t, hard, target.node.hard)
		require.Equal(t, hint, target.node.termHint)
	}
}

func TestLearnerConfirmation_ResendAndNewTerm(t *testing.T) {
	leader, target, lctx, tctx := confirmationFixture(t)
	leader.confirmLearner(lctx)
	first := confirmationWire(t, lctx)
	leader.confirmLearner(lctx)
	require.Empty(t, lctx.system.box.replies, "写出未结束不重复持有帧")
	write := leader.readPending[4]
	leader.written(lctx, raftWriteDone{lifetime: leader.lifetime, write: write})
	leader.confirmLearner(lctx)
	require.Equal(t, first, confirmationWire(t, lctx), "重发不作废在途应答")
	target.receiveLearnerConfirmation(tctx, first)
	response := confirmationWire(t, tctx)
	leader.receiveLearnerConfirmation(lctx, response)
	leader.node.follow(0)
	leader.learnerConfirmation(lctx, 4)
	require.False(t, (<-lctx.system.box.replies).Message().(RaftRuntimeLearnerConfirmation).Confirmed)
	out, err := leader.node.Campaign()
	require.NoError(t, err)
	drainBootstrapReplication(t, map[uint64]*RaftNode{1: leader.node, 4: target.node}, out)
	leader.store, err = replayRaftStore(leader.node, leader.store, nil)
	require.NoError(t, err)
	leader.applied = leader.store.Index()
	leader.written(lctx, raftWriteDone{lifetime: leader.lifetime, write: leader.readPending[4]})
	leader.confirmLearner(lctx)
	second := confirmationWire(t, lctx)
	require.NotEqual(t, first, second)
	leader.receiveLearnerConfirmation(lctx, response)
	require.Zero(t, leader.learnerConfirmations[4].applied, "旧任期响应不能恢复确认")
	target.store, err = replayRaftStore(target.node, target.store, nil)
	require.NoError(t, err)
	target.applied = target.store.Index()
	target.written(tctx, raftWriteDone{lifetime: target.lifetime, write: target.readPending[1]})
	target.receiveLearnerConfirmation(tctx, second)
	leader.receiveLearnerConfirmation(lctx, confirmationWire(t, tctx))
	leader.learnerConfirmation(lctx, 4)
	require.True(t, (<-lctx.system.box.replies).Message().(RaftRuntimeLearnerConfirmation).Confirmed)
}

func TestLearnerConfirmation_AdmissionAndSenderBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*RaftActor)
	}{
		{"not leader", func(a *RaftActor) { a.node.follow(0) }},
		{"not matched", func(a *RaftActor) { a.node.peers[4].match = 2 }},
		{"snapshot in progress", func(a *RaftActor) { a.node.peers[4].snapshot = true }},
		{"no reservation", func(a *RaftActor) { a.store.reservations = nil }},
		{"budget full", func(a *RaftActor) { a.pendingBytes = a.opts.MaxPendingBytes }},
		{"original group reserve", func(a *RaftActor) { a.opts.MaxPendingBytes = maxRaftPacketBytes }},
		{"pending higher term", func(a *RaftActor) { a.node.termHint++; a.node.termHint += a.node.hard.Term }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader, _, lctx, _ := confirmationFixture(t)
			tc.mutate(leader)
			sequence := leader.node.sequence
			leader.confirmLearner(lctx)
			require.Empty(t, lctx.system.box.replies)
			require.Empty(t, leader.learnerConfirmations)
			require.Equal(t, sequence, leader.node.sequence, "未准入不占请求编号")
		})
	}
	leader, target, lctx, tctx := confirmationFixture(t)
	leader.confirmLearner(lctx)
	wire := confirmationWire(t, lctx)
	sender := tctx.sender
	tctx.sender = &registrationRouteRef{address: "wrong:9101", path: "/raft"}
	target.receive(tctx, wire, time.Now())
	require.Empty(t, tctx.system.box.replies)
	tctx.sender = sender
	target.receive(tctx, wire, time.Now())
	response := confirmationWire(t, tctx)
	lctx.sender = &registrationRouteRef{address: "wrong:9104", path: "/raft"}
	leader.receive(lctx, response, time.Now())
	require.Zero(t, leader.learnerConfirmations[4].applied)
}

func TestLearnerConfirmation_HighTermDuringWAL(t *testing.T) {
	driver, ctx, gate, _ := newOperationDriver(t)
	ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "blocked", Value: []byte("value")}}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	packet := learnerConfirmationPacket{group: driver.node.cluster, digest: sha256.Sum256([]byte("reservation")), from: 4, to: 1, term: driver.node.hard.Term + 10, request: 1, revision: 2, applied: 2, response: true}
	data, err := encodeLearnerConfirmation(packet)
	require.NoError(t, err)
	driver.opts.Routes = map[uint64]vivid.ActorRef{4: &registrationRouteRef{address: "node-d:9104", path: "/raft"}}
	ctx.sender = driver.opts.Routes[4]
	hard, role := driver.node.hard, driver.node.role
	driver.duringPersistence(ctx, &RaftWire{Data: data})
	require.Equal(t, hard, driver.node.hard)
	require.Equal(t, role, driver.node.role)
	require.Zero(t, driver.node.termHint)
	require.False(t, driver.node.pending.revoked)
	require.True(t, driver.duringPersistence(ctx, RaftRuntimeLearnerConfirmationRequest{ID: 4}))
	query := operationReply(t, ctx).(RaftRuntimeLearnerConfirmation)
	require.NoError(t, query.Err)
	require.False(t, query.Confirmed)
	close(gate.resume)
	waitStorageSave(t, driver.operations.active.done)
	receiveOperation(t, driver, ctx)
}

func TestLearnerConfirmation_ClosedAndQueuedQueries(t *testing.T) {
	driver := &RaftActor{}
	ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 8)}}, self: &executionTestRef{}, sender: &executionTestRef{}}
	driver.enqueueOperation(ctx, RaftRuntimeLearnerConfirmationRequest{ID: 4})
	result := operationReply(t, ctx).(RaftRuntimeLearnerConfirmation)
	require.ErrorIs(t, result.Err, ErrRaftRuntimeClosed)
	require.EqualValues(t, 4, result.ID)
	driver.operations = &raftActorOperations{active: &raftOperation{}, count: maxRaftOperations}
	driver.enqueueOperation(ctx, RaftRuntimeLearnerConfirmationRequest{ID: 4})
	result = operationReply(t, ctx).(RaftRuntimeLearnerConfirmation)
	require.ErrorIs(t, result.Err, ErrRaftOperationCapacity)
}

func TestLearnerConfirmation_BoundedRotationAndBudget(t *testing.T) {
	leader, _, lctx, _ := confirmationFixture(t)
	registration, err := decodeRegisteredMembers(leader.store.records[memberRegistrationKey].Value)
	require.NoError(t, err)
	for id := uint64(2); id <= maxRaftMembers; id++ {
		if id != 4 {
			registration = append(registration, RegisteredMember{ID: id, Address: fmt.Sprintf("node-%d:9101", id)})
		}
	}
	proposeCommand(t, leader.node, memberRegistration(t, 2, registration...))
	leader.store, err = replayRaftStore(leader.node, leader.store, nil)
	require.NoError(t, err)
	for _, member := range registration {
		if member.ID == 1 || member.ID == 4 {
			continue
		}
		command, err := leader.store.PrepareLearnerReservation(leader.node.config, member.ID)
		require.NoError(t, err)
		proposeCommand(t, leader.node, command)
		leader.store, err = replayRaftStore(leader.node, leader.store, nil)
		require.NoError(t, err)
		leader.opts.Routes[member.ID] = &registrationRouteRef{address: member.Address, path: "/raft"}
	}
	leader.applied = leader.store.Index()
	publishBootstrapReplicas(t, leader.node, leader.store)
	for _, peer := range leader.node.peers {
		peer.match = leader.node.hard.Commit
	}
	seen := make(map[uint64]bool)
	for range maxRaftMembers - 1 {
		leader.confirmLearner(lctx)
		packet, err := decodeLearnerConfirmation(confirmationWire(t, lctx))
		require.NoError(t, err)
		require.False(t, seen[packet.to])
		seen[packet.to] = true
	}
	require.Len(t, leader.learnerConfirmations, maxRaftMembers-1)
	require.EqualValues(t, (maxRaftMembers-1)*learnerConfirmationBytes, leader.pendingBytes)
	sequence := leader.node.sequence
	for range maxRaftMembers {
		leader.confirmLearner(lctx)
	}
	require.Empty(t, lctx.system.box.replies, "旧写出未结束不能继续持有新帧")
	require.Equal(t, sequence, leader.node.sequence)
	for id, write := range leader.readPending {
		leader.written(lctx, raftWriteDone{lifetime: leader.lifetime, write: write})
		require.Nil(t, leader.readPending[id])
	}
	require.Zero(t, leader.pendingBytes)
	require.Zero(t, leader.bootstrapBytes)
}

func TestLearnerConfirmation_DifferentLeaderRequiresOwnConfirmation(t *testing.T) {
	initial := RaftConfig{GroupID: "confirmation-election", Voters: []uint64{1, 2, 3}, Registration: []RegisteredMember{{ID: 1, Address: "a:9101"}, {ID: 2, Address: "b:9102"}, {ID: 3, Address: "c:9103"}}}
	nodes := make(map[uint64]*RaftNode)
	routes := make(map[uint64]vivid.ActorRef)
	for id := uint64(1); id <= 3; id++ {
		config := initial
		config.NodeID = id
		var err error
		config, err = normalizeRaftConfig(config)
		require.NoError(t, err)
		nodes[id], err = newRaftNode(&memoryRaftStorage{config: config})
		require.NoError(t, err)
		routes[id] = &registrationRouteRef{address: initial.Registration[id-1].Address, path: "/raft"}
	}
	out, err := nodes[1].Campaign()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	members := append(append([]RegisteredMember(nil), initial.Registration...), RegisteredMember{ID: 4, Address: "d:9104"})
	data, err := EncodeCommand(memberRegistration(t, 0, members...))
	require.NoError(t, err)
	_, out, err = nodes[1].Propose(data)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	store, err := replayRaftStore(nodes[1], &Store{}, nil)
	require.NoError(t, err)
	config, err := store.PrepareRaftBootstrap(nodes[1].config, 4)
	require.NoError(t, err)
	command, err := store.PrepareLearnerReservation(nodes[1].config, 4)
	require.NoError(t, err)
	data, err = EncodeCommand(command)
	require.NoError(t, err)
	_, out, err = nodes[1].Propose(data)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	nodes[4], err = newRaftNode(&memoryRaftStorage{config: config})
	require.NoError(t, err)
	routes[4] = &registrationRouteRef{address: "d:9104", path: "/raft"}
	stores := make(map[uint64]*Store)
	for id := uint64(1); id <= 3; id++ {
		stores[id], err = replayRaftStore(nodes[id], &Store{}, nil)
		require.NoError(t, err)
		publishBootstrapReplicas(t, nodes[id], stores[id])
	}
	out, err = nodes[1].Heartbeat()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	stores[4], err = replayRaftStore(nodes[4], &Store{}, nil)
	require.NoError(t, err)
	old := learnerConfirmationPacket{group: nodes[1].cluster, digest: sha256.Sum256(stores[1].records[command.Key].Value), from: 1, to: 4, term: nodes[1].hard.Term, request: 900, revision: 3}
	oldWire, err := encodeLearnerConfirmation(old)
	require.NoError(t, err)
	out, err = nodes[2].Campaign()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	require.Equal(t, RaftLeader, nodes[2].role)
	makeDriver := func(id, from uint64) (*RaftActor, *operationTestContext) {
		stores[id], err = replayRaftStore(nodes[id], stores[id], nil)
		require.NoError(t, err)
		return &RaftActor{node: nodes[id], store: stores[id], applied: stores[id].Index(), lifetime: &raftActorLifetime{}, opts: RaftActorOptions{Config: nodes[id].config, Routes: routes, MaxPendingBytes: 16 << 20}, pending: make(map[uint64]*raftWrite), readPending: make(map[uint64]*raftWrite)}, &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 8)}}, self: routes[id], sender: routes[from]}
	}
	leader, lctx := makeDriver(2, 4)
	target, tctx := makeDriver(4, 1)
	target.receiveLearnerConfirmation(tctx, oldWire)
	require.Empty(t, tctx.system.box.replies, "旧Leader即使是初始成员也不能取得新确认")
	leader.confirmLearner(lctx)
	wire := confirmationWire(t, lctx)
	tctx.sender = routes[2]
	target.receiveLearnerConfirmation(tctx, wire)
	leader.receiveLearnerConfirmation(lctx, confirmationWire(t, tctx))
	leader.learnerConfirmation(lctx, 4)
	result := (<-lctx.system.box.replies).Message().(RaftRuntimeLearnerConfirmation)
	require.True(t, result.Confirmed)
	require.Equal(t, nodes[2].hard.Term, result.Term)
	require.False(t, nodes[2].member(4))
}

func TestLearnerConfirmation_ExhaustionStopsHeartbeat(t *testing.T) {
	leader, _, ctx, _ := confirmationFixture(t)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	leader.transfer, err = NewRaftSnapshotTransfer(leader.node, budget)
	require.NoError(t, err)
	// 普通心跳重发原批次，不占新编号；耗尽发生在随后的首次预留询问。
	_, err = leader.node.Heartbeat()
	require.NoError(t, err)
	leader.node.sequence = ^uint64(0)
	leader.opts.HeartbeatInterval = time.Millisecond
	require.NotPanics(t, func() { leader.tick(ctx, time.Now()) })
	require.ErrorIs(t, leader.err, ErrRaftExhausted)
	require.Nil(t, leader.node)
	require.True(t, leader.lifetime.closed.Load())
}

func TestLearnerConfirmation_CodecBounds(t *testing.T) {
	p := learnerConfirmationPacket{group: sha256.Sum256([]byte("group")), digest: sha256.Sum256([]byte("reservation")), from: 1, to: 4, term: 2, request: 3, revision: 4}
	for _, response := range []bool{false, true} {
		p.response = response
		if response {
			p.applied = 5
		}
		data, err := encodeLearnerConfirmation(p)
		require.NoError(t, err)
		decoded, err := decodeLearnerConfirmation(data)
		require.NoError(t, err)
		require.Equal(t, p, decoded)
		for size := range len(data) {
			_, err := decodeLearnerConfirmation(data[:size])
			require.ErrorIs(t, err, ErrInvalidLearnerConfirmation)
		}
		for index := range data {
			invalid := bytes.Clone(data)
			invalid[index] ^= 1
			_, err := decodeLearnerConfirmation(invalid)
			require.ErrorIs(t, err, ErrInvalidLearnerConfirmation)
		}
		for _, index := range []int{8, 9, 10, 11} {
			invalid := bytes.Clone(data)
			invalid[index] = 255
			binary.LittleEndian.PutUint32(invalid[12:], packetChecksum(invalid))
			_, err := decodeLearnerConfirmation(invalid)
			require.ErrorIs(t, err, ErrInvalidLearnerConfirmation)
		}
	}
}

func FuzzLearnerConfirmation_Decode(f *testing.F) {
	p := learnerConfirmationPacket{group: sha256.Sum256([]byte("group")), digest: sha256.Sum256([]byte("reservation")), from: 1, to: 4, term: 2, request: 3, revision: 4}
	data, _ := encodeLearnerConfirmation(p)
	f.Add(data)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		for pass := range 2 {
			if pass == 1 {
				if len(data) != learnerConfirmationBytes {
					return
				}
				data = bytes.Clone(data)
				binary.LittleEndian.PutUint32(data[12:], packetChecksum(data))
			}
			decoded, err := decodeLearnerConfirmation(data)
			if err == nil {
				encoded, err := encodeLearnerConfirmation(decoded)
				require.NoError(t, err)
				require.Equal(t, data, encoded)
			}
		}
	})
}

// BenchmarkLearnerConfirmation_Codec 测量单个128字节确认包的完整编解码，不含状态核对、WAL或网络。
func BenchmarkLearnerConfirmation_Codec(b *testing.B) {
	for _, response := range []bool{false, true} {
		b.Run(fmt.Sprint(response), func(b *testing.B) {
			p := learnerConfirmationPacket{group: sha256.Sum256([]byte("group")), digest: sha256.Sum256([]byte("reservation")), from: 1, to: 4, term: 2, request: 3, revision: 4, response: response}
			if response {
				p.applied = 5
			}
			b.ReportAllocs()
			for b.Loop() {
				data, err := encodeLearnerConfirmation(p)
				if err != nil {
					b.Fatal(err)
				}
				decoded, err := decodeLearnerConfirmation(data)
				if err != nil || decoded != p {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkLearnerConfirmation_RoundTrip 每次发起新询问，核对两端状态并消费请求和响应。
// 使用内存节点和测试邮箱，写出完成由基准驱动；不含Actor调度、Remoting信封编码、网络或WAL。
func BenchmarkLearnerConfirmation_RoundTrip(b *testing.B) {
	leader, target, lctx, tctx := confirmationFixture(b)
	leader.learnerConfirmations = make(map[uint64]learnerConfirmation)
	b.ReportAllocs()
	for b.Loop() {
		leader.learnerConfirmations[4] = learnerConfirmation{}
		leader.confirmLearner(lctx)
		request := (<-lctx.system.box.replies).Message().(*RaftWire).Data
		target.receiveLearnerConfirmation(tctx, request)
		response := (<-tctx.system.box.replies).Message().(*RaftWire).Data
		leader.receiveLearnerConfirmation(lctx, response)
		if leader.learnerConfirmations[4].applied != target.applied {
			b.Fatal("预留确认未完成")
		}
		leader.written(lctx, raftWriteDone{lifetime: leader.lifetime, write: leader.readPending[4]})
		target.written(tctx, raftWriteDone{lifetime: target.lifetime, write: target.readPending[1]})
	}
}
