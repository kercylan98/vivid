package clusterstore

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func bootstrapSuccessor(t testing.TB, large bool) (*RaftNode, *Store, RaftConfig) {
	t.Helper()
	leader, target, data := confirmedAdmission(t)
	nodes := map[uint64]*RaftNode{1: leader.node, 4: target.node}
	_, out, err := leader.node.appendConfiguration(RaftEntryLearnerAdmission, data)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	_, out, err = leader.node.proposeConfiguration([]uint64{1, 4}, nil)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	_, out, err = leader.node.completeConfiguration()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	out, err = target.node.Campaign()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	require.Equal(t, RaftLeader, target.node.role)
	_, out, err = target.node.proposeConfiguration([]uint64{4}, nil)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	_, out, err = target.node.completeConfiguration()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	require.False(t, target.node.member(1), "全部初始成员已经退出")
	store, err := replayRaftStore(target.node, &Store{}, nil)
	require.NoError(t, err)
	_, revision, err := store.RegisteredMembers()
	require.NoError(t, err)
	proposeCommand(t, target.node, memberRegistration(t, revision, target.node.config.Registration[0], RegisteredMember{ID: 4, Address: "node-d:9104"}, RegisteredMember{ID: 5, Address: "node-e:9105"}))
	store, err = replayRaftStore(target.node, store, nil)
	require.NoError(t, err)
	command, err := store.PrepareLearnerReservation(leader.node.config, 5)
	require.NoError(t, err)
	proposeCommand(t, target.node, command)
	if large {
		proposeCommand(t, target.node, Command{Operation: Put, Key: "large", Value: bytes.Repeat([]byte("v"), maxValueBytes)})
	}
	store, err = replayRaftStore(target.node, store, nil)
	require.NoError(t, err)
	publishBootstrapReplicas(t, target.node, store)
	config, _, err := store.reservedRaftBootstrap(target.node.config, 5)
	require.NoError(t, err)
	return target.node, store, config
}

func successorTransfer(t testing.TB, large bool) (*RaftNode, *Store, *RaftNode, *RaftSnapshotTransfer, *RaftSnapshotTransfer, *SnapshotTransferBudget) {
	t.Helper()
	leader, store, config := bootstrapSuccessor(t, large)
	require.NoError(t, leader.Compact(store.Snapshot()))
	_, err := leader.Heartbeat()
	require.NoError(t, err)
	require.True(t, leader.peers[5].snapshot)
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "target.wal"), config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	target, err := NewRaftNode(storage)
	require.NoError(t, err)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	sender, err := NewRaftSnapshotTransfer(leader, budget)
	require.NoError(t, err)
	receiver, err := NewRaftSnapshotTransfer(target, budget)
	require.NoError(t, err)
	t.Cleanup(sender.Close)
	t.Cleanup(receiver.Close)
	return leader, store, target, sender, receiver, budget
}

func TestRaftBootstrapSnapshot_SuccessorAndRestart(t *testing.T) {
	for _, large := range []bool{false, true} {
		t.Run(map[bool]string{false: "small", true: "large"}[large], func(t *testing.T) {
			leader, store, target, sender, receiver, budget := successorTransfer(t, large)
			now := time.Now()
			frame, err := sender.Send(5, now)
			require.NoError(t, err)
			for count := 0; frame != nil; count++ {
				require.Less(t, count, 40)
				packet := decodeTransferFrame(t, frame)
				require.Equal(t, "node-d:9104", receiver.bootstrapSource(packet))
				ack, out, err := receiver.Step(packet, now)
				require.NoError(t, err)
				require.Empty(t, out)
				frame.Release()
				response := decodeTransferFrame(t, ack)
				if !response.Done {
					require.Zero(t, target.hard.Commit)
					require.False(t, target.member(4))
					require.True(t, target.bootstrapping())
				}
				frame, out, err = sender.Step(response, now)
				require.NoError(t, err)
				ack.Release()
				drainBootstrapReplication(t, map[uint64]*RaftNode{4: leader, 5: target}, out)
			}
			restored, err := replayRaftStore(target, &Store{}, nil)
			require.NoError(t, err)
			require.Equal(t, store.Snapshot(), restored.Snapshot())
			require.True(t, target.member(4))
			require.True(t, target.bootstrapping(), "安装快照不能代替目标自身接纳")
			require.Zero(t, target.hard.Vote)
			require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
			storage := target.storage.(*RaftStorage)
			path, config := storage.path, target.config
			require.NoError(t, storage.Close())
			storage, err = OpenRaftStorage(path, config)
			require.NoError(t, err)
			defer storage.Close()
			target, err = NewRaftNode(storage)
			require.NoError(t, err)
			_, err = replayRaftStore(target, &Store{}, nil)
			require.NoError(t, err)
			require.True(t, target.member(4))
			require.True(t, target.bootstrapping())
		})
	}
}

func TestRaftBootstrapSnapshot_RejectBeforeTermAndBudget(t *testing.T) {
	_, _, target, sender, receiver, budget := successorTransfer(t, true)
	frame, err := sender.Send(5, time.Now())
	require.NoError(t, err)
	defer frame.Release()
	packet := decodeTransferFrame(t, frame)
	for _, tc := range []struct {
		name string
		edit func(*SnapshotPacket)
	}{
		{"unknown", func(p *SnapshotPacket) { p.ID.From = 9 }},
		{"wrong group", func(p *SnapshotPacket) { p.ID.Cluster[0] ^= 1 }},
		{"not first", func(p *SnapshotPacket) { p.Offset = SnapshotChunkBytes; p.Data = p.Data[:SnapshotChunkBytes] }},
		{"bad metadata", func(p *SnapshotPacket) { p.Data[28] ^= 1 }},
		{"wrong log term", func(p *SnapshotPacket) { p.ID.LogTerm++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := packet
			p.Data = bytes.Clone(p.Data)
			p.ID.Term += 20
			tc.edit(&p)
			hard, used := target.hard, budget.Usage()
			_, _, err := receiver.Step(p, time.Now())
			require.Error(t, err)
			require.Equal(t, hard, target.hard)
			require.Zero(t, target.termHint)
			require.Equal(t, used, budget.Usage())
			require.Nil(t, receiver.incoming)
		})
	}
	// 无快照的高任期普通复制不能借未知新编号观察任期。
	m := RaftMessage{Cluster: target.cluster, Type: RaftAppendRequest, From: 4, To: 5, Term: 99, Request: 1}
	require.True(t, validRaftMessage(m))
	_, err = target.Step(m)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.Zero(t, target.hard.Term)
	// 本地已知并移除的编号不能从对方快照重新取得临时准入。
	progress, err := target.storage.snapshotConfiguration(RaftSnapshot{Index: packet.ID.Index, Term: packet.ID.LogTerm, Data: packet.Data})
	require.NoError(t, err)
	progress.stable.Voters = []uint64{1}
	target.configuration = progress
	require.Empty(t, target.snapshotSource(4, RaftSnapshot{Index: packet.ID.Index, Term: packet.ID.LogTerm, Data: packet.Data}))
}

func TestRaftBootstrapSnapshot_SessionAndCommittedEvidence(t *testing.T) {
	_, _, target, sender, receiver, budget := successorTransfer(t, true)
	now := time.Now()
	frame, err := sender.Send(5, now)
	require.NoError(t, err)
	packet := decodeTransferFrame(t, frame)
	ack, _, err := receiver.Step(packet, now)
	require.NoError(t, err)
	frame.Release()
	response := decodeTransferFrame(t, ack)
	frame, _, err = sender.Step(response, now)
	require.NoError(t, err)
	ack.Release()
	defer frame.Release()
	second := decodeTransferFrame(t, frame)
	require.NotZero(t, second.Offset)
	wrong := second
	wrong.ID.Session[0] ^= 1
	hard := target.hard
	_, _, err = receiver.Step(wrong, now)
	require.Error(t, err)
	require.Equal(t, hard, target.hard)
	require.NotNil(t, receiver.incoming)
	// 本地发布新的配置后，未完成会话不得继续沿用首块许可。
	target.configuration = &raftConfigurationProgress{stable: target.config}
	require.NoError(t, receiver.Expire(now))
	require.Nil(t, receiver.incoming)
	_, _, err = receiver.Step(second, now)
	require.Error(t, err)
	require.Equal(t, hard, target.hard)
	frame.Release()
	sender.Close()
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}

func TestRaftBootstrapSnapshot_AutomaticCheckpoint(t *testing.T) {
	n, store, _ := bootstrapSuccessor(t, false)
	entries, err := n.Committed(0)
	require.NoError(t, err)
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "leader.wal"), n.config)
	require.NoError(t, err)
	defer storage.Close()
	hard := n.hard
	hard.Vote = 0
	require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: entries}))
	// 首先恢复历史，再保存本任期已存在的自投票，不能在接纳前伪造授票。
	require.NoError(t, storage.Save(RaftUpdate{HardState: n.hard}))
	n.storage = storage
	a := &RaftActor{node: n, storage: storage, store: store, applied: store.Index(), registrationRevision: store.records[memberRegistrationKey].Revision}
	// 自动维护容量不足不能停止仍可运行的原组；恢复容量后继续准备，不丢失引导需求。
	for _, capacity := range []error{ErrRaftCapacity, ErrJournalCapacity} {
		n.storage = &bootstrapCompactStorage{raftNodeStorage: storage, err: capacity}
		require.NoError(t, a.prepareBootstrapSnapshot())
		require.NoError(t, n.available())
		require.Equal(t, RaftLeader, n.role)
		require.Zero(t, storage.state.baseIndex)
	}
	n.storage = storage
	require.NoError(t, a.prepareBootstrapSnapshot())
	index := storage.state.baseIndex
	require.Equal(t, a.applied, index)
	require.NoError(t, a.prepareBootstrapSnapshot())
	require.Equal(t, index, storage.state.baseIndex)
	image := raftJournalImage(t, storage)
	proposeCommand(t, n, Command{Operation: Put, Key: "ordinary", Value: []byte("value")})
	a.store, err = replayRaftStore(n, a.store, nil)
	require.NoError(t, err)
	a.applied = a.store.Index()
	before, _ := storage.SnapshotMetadata()
	require.NoError(t, a.prepareBootstrapSnapshot())
	after, _ := storage.SnapshotMetadata()
	require.Equal(t, before, after, "普通日志不能触发重复引导压缩")
	require.NotEqual(t, image, raftJournalImage(t, storage))
	a.registrationRevision = a.applied
	n.storage = &bootstrapCompactStorage{raftNodeStorage: storage, err: io.ErrUnexpectedEOF}
	require.ErrorIs(t, a.prepareBootstrapSnapshot(), io.ErrUnexpectedEOF)
	require.ErrorIs(t, n.available(), io.ErrUnexpectedEOF, "真实持久化失败仍须停止参与")
}

type bootstrapCompactStorage struct {
	raftNodeStorage
	err error
}

func (s *bootstrapCompactStorage) Compact([]byte) error { return s.err }

func TestRaftBootstrapSnapshot_TransportIdentity(t *testing.T) {
	_, _, target, sender, receiver, budget := successorTransfer(t, true)
	frame, err := sender.Send(5, time.Now())
	require.NoError(t, err)
	defer frame.Release()
	ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 8)}, notifications: make(chan vivid.Message, 8)}, self: &registrationRouteRef{address: "node-e:9105", path: "/raft"}}
	a := &RaftActor{node: target, transfer: receiver, opts: RaftActorOptions{Config: target.config, Routes: map[uint64]vivid.ActorRef{5: ctx.self}, MaxPendingBytes: 16 << 20, ElectionMin: time.Second, ElectionMax: 2 * time.Second}, pending: make(map[uint64]*raftWrite), readPending: make(map[uint64]*raftWrite), lifetime: &raftActorLifetime{}}
	for _, ref := range []vivid.ActorRef{
		nil,
		&registrationRouteRef{address: "wrong:9104", path: "/raft"},
		&registrationRouteRef{address: "node-d:9104", path: "/wrong"},
		&registrationRouteRef{address: "node-d:9104", path: "/raft", virtual: true},
	} {
		ctx.sender = ref
		before := budget.Usage()
		a.receive(ctx, frame.Bytes, time.Now())
		require.Zero(t, target.hard.Term)
		require.Zero(t, target.termHint)
		require.Equal(t, before, budget.Usage())
		require.Empty(t, ctx.system.box.replies)
	}
	ctx.sender = &registrationRouteRef{address: "node-d:9104", path: "/raft"}
	a.receive(ctx, frame.Bytes, time.Now())
	require.NotZero(t, target.hard.Term)
	require.NotNil(t, receiver.incoming)
	require.Nil(t, a.opts.Routes[4], "首块只允许本会话应答，不发布到成员联络表")
	envelope := <-ctx.system.box.replies
	require.True(t, ctx.sender.Equals(envelope.Receiver()))
	ack, err := DecodeSnapshotPacket(envelope.Message().(*RaftWire).Data)
	require.NoError(t, err)
	require.False(t, ack.Done)
	require.Zero(t, target.hard.Commit)
	require.Zero(t, target.hard.Vote)
	receiver.frames[4].Release() // 测试邮箱不执行远程写出，显式结束其帧持有。
	receiver.Close()
}

func TestRaftBootstrapSnapshot_RequiresCommittedVoterAndHistory(t *testing.T) {
	_, _, target, sender, receiver, budget := successorTransfer(t, true)
	frame, err := sender.Send(5, time.Now())
	require.NoError(t, err)
	defer frame.Release()
	packet := decodeTransferFrame(t, frame)
	snapshot := RaftSnapshot{Index: packet.ID.Index, Term: packet.ID.LogTerm, Data: packet.Data}
	for _, tc := range []struct {
		name string
		edit func(*raftConfigurationProgress)
	}{
		{"learner", func(p *raftConfigurationProgress) { p.stable.Voters, p.stable.Learners = []uint64{1}, []uint64{4} }},
		{"missing history", func(p *raftConfigurationProgress) { p.admitted = nil }},
		{"future admission term", func(p *raftConfigurationProgress) { p.admitted[0].term = snapshot.Term + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			progress, err := target.storage.snapshotConfiguration(snapshot)
			require.NoError(t, err)
			tc.edit(progress)
			p := packet
			p.ID.Term += 10
			prefix := raftSnapshotPrefix(snapshot.Index, snapshot.Term, encodeRaftCheckpointConfiguration(progress))
			p.Data = append(prefix, bytes.Repeat([]byte("v"), SnapshotChunkBytes-len(prefix))...)
			used := budget.Usage()
			_, _, err = receiver.Step(p, time.Now())
			require.Error(t, err)
			require.Zero(t, target.hard.Term)
			require.Zero(t, target.termHint)
			require.Equal(t, used, budget.Usage())
		})
	}
	// 已隔离的原成员也可直接取得新配置快照，不需要先放行未知普通复制。
	initial := target.config
	initial.NodeID, initial.Bootstrap = 1, nil
	stale, err := newRaftNode(&memoryRaftStorage{config: initial})
	require.NoError(t, err)
	require.Equal(t, "node-d:9104", stale.snapshotSource(4, snapshot))
}

// BenchmarkRaftBootstrapSnapshot_Admission 只测首块配置与发送身份准入，不含整份接收分配或WAL。
func BenchmarkRaftBootstrapSnapshot_Admission(b *testing.B) {
	for _, count := range []int{1, maxRaftMembers - 1} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			initial, progress, store := admissionCheckpointFixture(b, count)
			id := uint64(count + 1)
			progress.stable.Version++
			progress.stable.Voters, progress.stable.Learners = []uint64{id}, nil
			data := append(raftSnapshotPrefix(store.Index(), 1, encodeRaftCheckpointConfiguration(progress)), byte(0))
			snapshot := RaftSnapshot{Index: store.Index(), Term: 1, Data: data}
			target, err := newRaftNode(&memoryRaftStorage{config: initial})
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				if target.snapshotSource(id, snapshot) == "" {
					b.Fatal("未取得后接纳发送方身份")
				}
			}
		})
	}
}

func TestRaftBootstrapSnapshot_FullValidationAndStorageFailure(t *testing.T) {
	for _, mode := range []string{"digest", "storage"} {
		t.Run(mode, func(t *testing.T) {
			_, _, target, sender, receiver, budget := successorTransfer(t, false)
			if mode == "storage" {
				disk := target.storage.(*RaftStorage)
				target.storage = &failingSnapshotStorage{RaftStorage: disk, stage: "snapshot", err: io.ErrUnexpectedEOF}
			}
			frame, err := sender.Send(5, time.Now())
			require.NoError(t, err)
			packet := decodeTransferFrame(t, frame)
			if mode == "digest" {
				packet.Data = bytes.Clone(packet.Data)
				packet.Data[len(packet.Data)-1] ^= 1
			}
			ack, _, err := receiver.Step(packet, time.Now())
			require.Error(t, err)
			require.Nil(t, ack, "完整校验或持久化失败不能发送Done")
			require.Zero(t, target.hard.Commit)
			require.False(t, target.member(4))
			require.True(t, target.bootstrapping())
			require.Nil(t, receiver.incoming)
			require.False(t, receiver.completed)
			frame.Release()
			sender.Close()
			receiver.Close()
			require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
		})
	}
}
