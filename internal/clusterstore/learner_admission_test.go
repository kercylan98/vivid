package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"

	"github.com/stretchr/testify/require"
)

func confirmedAdmission(t testing.TB) (*RaftActor, *RaftActor, []byte) {
	t.Helper()
	leader, target, lctx, tctx := confirmationFixture(t)
	leader.confirmLearner(lctx)
	target.receiveLearnerConfirmation(tctx, confirmationWire(t, lctx))
	leader.receiveLearnerConfirmation(lctx, confirmationWire(t, tctx))
	data, err := leader.learnerAdmissionData(4)
	require.NoError(t, err)
	return leader, target, data
}

func TestLearnerAdmission_CommitAndReplicaRecovery(t *testing.T) {
	leader, target, data := confirmedAdmission(t)
	n := leader.node
	last, err := n.storage.LastIndex()
	require.NoError(t, err)
	index, out, err := n.appendConfiguration(RaftEntryLearnerAdmission, data)
	require.NoError(t, err)
	require.Equal(t, last+1, index)
	require.True(t, n.member(4))
	require.False(t, n.bootstrapReplica(4))
	require.EqualValues(t, 2, n.configurationVersion())
	drainBootstrapReplication(t, map[uint64]*RaftNode{1: n, 4: target.node}, out)
	status, err := target.node.Status()
	require.NoError(t, err)
	require.True(t, status.Learner)
	require.False(t, status.Bootstrapping)
	_, err = target.node.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	leader.store, err = replayRaftStore(n, leader.store, nil)
	require.NoError(t, err)
	target.store, err = replayRaftStore(target.node, target.store, nil)
	require.NoError(t, err)
	require.Equal(t, leader.store.Snapshot(), target.store.Snapshot())
	for _, driver := range []*RaftActor{leader, target} {
		require.NoError(t, driver.node.Compact(driver.store.Snapshot()))
		snapshot, err := driver.node.Snapshot()
		require.NoError(t, err)
		_, metadata, err := splitRaftSnapshot(snapshot)
		require.NoError(t, err)
		require.Equal(t, "VIVIDSC2", string(metadata[:8]))
		path := filepath.Join(t.TempDir(), "node.wal")
		storage, err := CreateRaftStorage(path, driver.node.config)
		require.NoError(t, err)
		require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: driver.node.hard.Term}}))
		require.NoError(t, storage.InstallSnapshot(snapshot))
		require.NoError(t, storage.Close())
		storage, err = OpenRaftStorage(path, driver.node.config)
		require.NoError(t, err)
		restored, err := NewRaftNode(storage)
		require.NoError(t, err)
		_, err = replayRaftStore(restored, &Store{}, nil)
		require.NoError(t, err)
		require.True(t, restored.member(4))
		require.False(t, restored.bootstrapping())
		require.Len(t, restored.configuration.admitted, 1)
		require.NoError(t, storage.Close())
	}
}

func TestLearnerAdmission_UncommittedRollbackAndValidation(t *testing.T) {
	leader, _, data := confirmedAdmission(t)
	n := leader.node
	// 直接保存未提交接纳，配置不能提前生效，冲突覆盖须清空暂存。
	last, _ := n.storage.LastIndex()
	hard := n.hard
	require.NoError(t, n.save(hard, []RaftEntry{{Index: last + 1, Term: hard.Term, Type: RaftEntryLearnerAdmission, Data: data}}))
	require.False(t, n.member(4))
	require.NotNil(t, n.configuration.pendingAdmission)
	_, err := n.configurationData([]uint64{1}, []uint64{4})
	require.ErrorIs(t, err, ErrRaftConfigurationInProgress)
	hard.Term++
	require.NoError(t, n.save(hard, []RaftEntry{{Index: last + 1, Term: hard.Term}}))
	require.Nil(t, n.configuration)
	require.False(t, n.member(4))
	for _, mutate := range []func(*raftLearnerAdmission){
		func(r *raftLearnerAdmission) { r.change.Voters = []uint64{1, 4}; r.change.Learners = nil },
		func(r *raftLearnerAdmission) { r.change.Previous[0] ^= 1 },
		func(r *raftLearnerAdmission) { r.reservation.Address = "wrong:9104" },
		func(r *raftLearnerAdmission) { r.revision-- },
	} {
		fresh, _, valid := confirmedAdmission(t)
		r, err := decodeLearnerAdmission(valid)
		require.NoError(t, err)
		mutate(&r)
		before := fresh.node.hard
		_, _, err = fresh.node.appendConfiguration(RaftEntryLearnerAdmission, r.encode())
		require.Error(t, err)
		require.Equal(t, before, fresh.node.hard)
		require.False(t, fresh.node.member(4))
	}
	r, err := decodeLearnerAdmission(data)
	require.NoError(t, err)
	for size := range len(data) {
		_, err := decodeLearnerAdmission(data[:size])
		require.Error(t, err)
	}
	require.Equal(t, data, r.encode())
}

func TestLearnerAdmission_RequiresCurrentConfirmation(t *testing.T) {
	leader, _, _ := confirmedAdmission(t)
	before := leader.node.sequence
	c := leader.learnerConfirmations[4]
	c.term++
	leader.learnerConfirmations[4] = c
	_, err := leader.learnerAdmissionData(4)
	require.ErrorIs(t, err, ErrRaftLearnerUnconfirmed)
	require.Equal(t, before, leader.node.sequence)
	require.False(t, leader.node.member(4))
}

func TestLearnerAdmission_SnapshotBindingAndHistory(t *testing.T) {
	leader, _, data := confirmedAdmission(t)
	_, _, err := leader.node.appendConfiguration(RaftEntryLearnerAdmission, data)
	require.NoError(t, err)
	leader.store, err = replayRaftStore(leader.node, leader.store, nil)
	require.NoError(t, err)
	metadata := encodeRaftCheckpointConfiguration(leader.node.configuration)
	for size := range len(metadata) {
		if size == 0 {
			continue
		}
		_, err := decodeRaftCheckpointConfiguration(metadata[:size], leader.node.config, leader.store.Index())
		require.Error(t, err)
	}
	decoded, err := decodeRaftCheckpointConfiguration(metadata, leader.node.config, leader.store.Index())
	require.NoError(t, err)
	require.Equal(t, metadata, encodeRaftCheckpointConfiguration(decoded))
	wrong, err := Restore(leader.store.Snapshot())
	require.NoError(t, err)
	delete(wrong.records, learnerReservationKey(4))
	require.ErrorIs(t, checkAdmissionSnapshot(leader.node.config, wrong, decoded), ErrRaftIdentity)
	old := *decoded
	old.admitted = nil
	storage := &RaftStorage{config: leader.node.config, state: raftPersistentState{hard: leader.node.hard, configuration: decoded, baseIndex: leader.node.hard.Commit, baseConfiguration: decoded}}
	require.ErrorIs(t, storage.checkSnapshotProgress(&old), ErrRaftConfigurationConflict)
	// 已接纳历史被移除后保留，不因登记仍存在而退回待接纳复制。
	_, _, err = leader.node.proposeConfiguration([]uint64{1}, nil)
	require.NoError(t, err)
	_, _, err = leader.node.completeConfiguration()
	require.NoError(t, err)
	require.False(t, leader.node.member(4))
	require.False(t, leader.node.bootstrapReplica(4))
	require.Len(t, leader.node.configuration.admitted, 1)
	_, _, err = leader.node.proposeConfiguration([]uint64{1}, []uint64{4})
	require.ErrorIs(t, err, ErrRaftConfigurationConflict, "已退役的接纳编号不能通过角色变更重新加入")
	_, err = leader.learnerAdmissionData(4)
	require.ErrorIs(t, err, ErrRaftConfigurationUnsupported)
	require.True(t, bytes.HasPrefix(encodeRaftCheckpointConfiguration(leader.node.configuration), []byte("VIVIDSC2")))
}

func TestLearnerAdmission_WALPublishFailureAndRecovery(t *testing.T) {
	for _, mode := range []string{"publish", "sync-failure", "reopen-before-publish"} {
		t.Run(mode, func(t *testing.T) {
			leader, _, data := confirmedAdmission(t)
			n := leader.node
			path := filepath.Join(t.TempDir(), "node.wal")
			storage, err := CreateRaftStorage(path, n.config)
			require.NoError(t, err)
			defer func() { storage.Close() }()
			entries, err := n.Committed(0)
			require.NoError(t, err)
			require.NoError(t, storage.Save(RaftUpdate{HardState: n.hard, Entries: entries}))
			n.storage = storage
			if mode == "sync-failure" {
				storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
			}
			proposal, err := n.prepareConfigurationEntry(RaftEntryLearnerAdmission, data)
			require.NoError(t, err)
			require.False(t, n.member(4))
			require.Nil(t, n.configuration)
			proposal.persist()
			require.False(t, n.member(4), "Sync返回不能提前发布角色")
			if mode == "reopen-before-publish" {
				require.NoError(t, storage.Close())
				storage, err = OpenRaftStorage(path, n.config)
				require.NoError(t, err)
				n, err = NewRaftNode(storage)
				require.NoError(t, err)
				require.True(t, n.member(4))
				_, err = replayRaftStore(n, &Store{}, nil)
				require.NoError(t, err)
				return
			}
			_, _, err = n.advanceProposal(proposal)
			if mode == "sync-failure" {
				require.Error(t, err)
				require.False(t, n.member(4))
				return
			}
			require.NoError(t, err)
			require.True(t, n.member(4))
			store, err := replayRaftStore(n, leader.store, nil)
			require.NoError(t, err)
			require.NoError(t, n.Compact(store.Snapshot()))
			require.NoError(t, storage.Close())
			storage, err = OpenRaftStorage(path, n.config)
			require.NoError(t, err)
			n, err = NewRaftNode(storage)
			require.NoError(t, err)
			require.True(t, n.member(4))
		})
	}
}

func TestLearnerAdmission_MajorityAndNewLeader(t *testing.T) {
	// 将确认夹具扩展为三投票组，使用同一持久化约束完成预留及确认。
	initial := RaftConfig{GroupID: "admission-majority", Voters: []uint64{1, 2, 3}, Registration: []RegisteredMember{{ID: 1, Address: "a:9101"}, {ID: 2, Address: "b:9102"}, {ID: 3, Address: "c:9103"}}}
	nodes := make(map[uint64]*RaftNode)
	for id := uint64(1); id <= 3; id++ {
		config := initial
		config.NodeID = id
		config, err := normalizeRaftConfig(config)
		require.NoError(t, err)
		nodes[id], err = newRaftNode(&memoryRaftStorage{config: config})
		require.NoError(t, err)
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
	store, err = replayRaftStore(nodes[1], store, nil)
	require.NoError(t, err)
	nodes[4], err = newRaftNode(&memoryRaftStorage{config: config})
	require.NoError(t, err)
	for id := uint64(1); id <= 3; id++ {
		s, err := replayRaftStore(nodes[id], &Store{}, nil)
		require.NoError(t, err)
		publishBootstrapReplicas(t, nodes[id], s)
	}
	out, err = nodes[1].Heartbeat()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	driver := &RaftActor{node: nodes[1], store: store, applied: store.Index(), learnerConfirmations: map[uint64]learnerConfirmation{4: {term: nodes[1].hard.Term, request: 99, revision: 3, applied: 3, digest: sha256.Sum256(command.Value)}}}
	data, err = driver.learnerAdmissionData(4)
	require.NoError(t, err)
	index, out, err := nodes[1].appendConfiguration(RaftEntryLearnerAdmission, data)
	require.NoError(t, err)
	require.Less(t, nodes[1].hard.Commit, index)
	require.False(t, nodes[1].member(4))
	// 只有接收副本应答也不能提交接纳，先隔离原投票组。
	var queue []RaftMessage
	for _, m := range out {
		if m.To == 4 {
			queue = append(queue, m)
		}
	}
	drainBootstrapReplication(t, nodes, queue)
	require.False(t, nodes[1].member(4))
	require.Less(t, nodes[1].hard.Commit, index)
	out, err = nodes[1].Heartbeat()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	for _, n := range nodes {
		require.True(t, n.member(4))
		require.False(t, n.quorum().voter(4))
	}
	out, err = nodes[2].Campaign()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	require.Equal(t, RaftLeader, nodes[2].role)
	data, err = EncodeCommand(Command{Operation: Put, Key: "after-election", Value: []byte("value")})
	require.NoError(t, err)
	_, out, err = nodes[2].Propose(data)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	require.Equal(t, nodes[2].hard.Commit, nodes[4].hard.Commit)
	_, err = nodes[4].Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	// 晋升后的新编号也必须能够选主；每任期选票沿用同一WAL约束。
	_, out, err = nodes[2].proposeConfiguration([]uint64{1, 2, 3, 4}, nil)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	_, out, err = nodes[2].completeConfiguration()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	out, err = nodes[4].Campaign()
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	require.Equal(t, RaftLeader, nodes[4].role)
	require.EqualValues(t, 4, nodes[4].hard.Vote)
	// 后接纳的Leader继续使用原组锚点导出其他新目标，不把自身当作初始voter。
	store, err = replayRaftStore(nodes[4], &Store{}, nil)
	require.NoError(t, err)
	members = append(members, RegisteredMember{ID: 5, Address: "e:9105"})
	_, revision, err := store.RegisteredMembers()
	require.NoError(t, err)
	data, err = EncodeCommand(memberRegistration(t, revision, members...))
	require.NoError(t, err)
	_, out, err = nodes[4].Propose(data)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	store, err = replayRaftStore(nodes[4], store, nil)
	require.NoError(t, err)
	command, err = store.PrepareLearnerReservation(nodes[1].config, 5)
	require.NoError(t, err)
	data, err = EncodeCommand(command)
	require.NoError(t, err)
	_, out, err = nodes[4].Propose(data)
	require.NoError(t, err)
	drainBootstrapReplication(t, nodes, out)
	store, err = replayRaftStore(nodes[4], store, nil)
	require.NoError(t, err)
	fromNewLeader, _, err := store.reservedRaftBootstrap(nodes[4].config, 5)
	require.NoError(t, err)
	fromOriginal, _, err := store.reservedRaftBootstrap(nodes[1].config, 5)
	require.NoError(t, err)
	require.Equal(t, fromOriginal, fromNewLeader)
	require.Equal(t, nodes[1].config.Voters, fromNewLeader.Voters)
	require.NotContains(t, fromNewLeader.Voters, uint64(4))
}

func FuzzLearnerAdmission_Decode(f *testing.F) {
	_, _, data := confirmedAdmission(f)
	f.Add(data)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := decodeLearnerAdmission(data)
		if err == nil {
			require.Equal(t, data, r.encode())
		}
	})
}

// BenchmarkLearnerAdmission_Prepare 测量已确认副本的接纳记录准备，不含确认往返、WAL或网络。
func BenchmarkLearnerAdmission_Prepare(b *testing.B) {
	leader, _, _ := confirmedAdmission(b)
	b.ReportAllocs()
	for b.Loop() {
		data, err := leader.learnerAdmissionData(4)
		if err != nil || len(data) == 0 {
			b.Fatal(err)
		}
	}
}

func TestLearnerAdmission_CheckpointFirstChunkBound(t *testing.T) {
	// 最大地址与接纳数的元数据上界必须能完整放入首块，不能先分配完整业务快照。
	require.Less(t, maxRaftCheckpointConfigurationBytes+raftSnapshotHeaderBytes, SnapshotChunkBytes, fmt.Sprint(maxRaftCheckpointConfigurationBytes))
}

func TestLearnerAdmission_UncommittedSnapshotAndLaterAdmission(t *testing.T) {
	leader, _, data := confirmedAdmission(t)
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, leader.node.config)
	require.NoError(t, err)
	defer func() { storage.Close() }()
	entries, err := leader.node.Committed(0)
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: leader.node.hard, Entries: entries}))
	leader.node.storage = storage
	require.NoError(t, leader.node.save(leader.node.hard, []RaftEntry{{Index: 4, Term: 1, Type: RaftEntryLearnerAdmission, Data: data}}))
	require.NoError(t, leader.node.Compact(leader.store.Snapshot()))
	require.False(t, leader.node.member(4))
	require.NotNil(t, leader.node.configuration.pendingAdmission)
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, leader.node.config)
	require.NoError(t, err)
	n, err := NewRaftNode(storage)
	require.NoError(t, err)
	require.False(t, n.member(4))
	require.NotNil(t, n.configuration.pendingAdmission)
	hard := n.hard
	hard.Commit = 4
	require.NoError(t, n.save(hard, nil))
	require.True(t, n.member(4))
	store, err := replayRaftStore(n, &Store{}, nil)
	require.NoError(t, err)
	require.NoError(t, n.Compact(store.Snapshot()))
	// 快照后的新接纳须从快照中的预留恢复依据，而非依赖已压缩日志。
	command := memberRegistration(t, 2, n.config.Registration[0], RegisteredMember{ID: 4, Address: "node-d:9104"}, RegisteredMember{ID: 5, Address: "node-e:9105"})
	data, err = EncodeCommand(command)
	require.NoError(t, err)
	for _, payload := range [][]byte{data} {
		last, _ := storage.LastIndex()
		hard = n.hard
		hard.Commit = last + 1
		require.NoError(t, n.save(hard, []RaftEntry{{Index: last + 1, Term: 1, Data: payload}}))
	}
	store, err = replayRaftStore(n, store, nil)
	require.NoError(t, err)
	command, err = store.PrepareLearnerReservation(n.config, 5)
	require.NoError(t, err)
	data, err = EncodeCommand(command)
	require.NoError(t, err)
	hard = n.hard
	hard.Commit++
	require.NoError(t, n.save(hard, []RaftEntry{{Index: hard.Commit, Term: 1, Data: data}}))
	store, err = replayRaftStore(n, store, nil)
	require.NoError(t, err)
	require.NoError(t, n.Compact(store.Snapshot()))
	r, _ := decodeLearnerReservation(command.Value)
	change, err := runtimeConfigurationChange(n.configuration.stable, n.configuration.stable.Voters, []uint64{4, 5})
	require.NoError(t, err)
	cf, _ := decodeRaftConfigurationChange(change)
	admission := raftLearnerAdmission{change: cf, reservation: r, revision: store.Index(), term: 1, request: 20, applied: store.Index()}
	hard = n.hard
	hard.Commit++
	require.NoError(t, n.save(hard, []RaftEntry{{Index: hard.Commit, Term: 1, Type: RaftEntryLearnerAdmission, Data: admission.encode()}}))
	require.True(t, n.member(5))
	require.Len(t, n.configuration.admitted, 2)
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, n.config)
	require.NoError(t, err)
	n, err = NewRaftNode(storage)
	require.NoError(t, err)
	require.True(t, n.member(5))
}

func TestLearnerAdmission_RequestRejections(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request RaftRuntimeAdmitLearner
		want    error
	}{
		{"no confirmation", RaftRuntimeAdmitLearner{ID: 4, ExpectedVersion: 1}, ErrRaftLearnerUnconfirmed},
		{"wrong version", RaftRuntimeAdmitLearner{ID: 4, ExpectedVersion: 2}, ErrRaftConfigurationConflict},
		{"negative timeout", RaftRuntimeAdmitLearner{ID: 4, ExpectedVersion: 1, Timeout: -time.Second}, ErrInvalidRaftConfigurationRequest},
		{"unknown target", RaftRuntimeAdmitLearner{ID: 9, ExpectedVersion: 1}, ErrRaftConfigurationUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader, _, lctx, _ := confirmationFixture(t)
			op := &raftOperation{request: raftOperationRequest{message: tc.request, sender: lctx.sender, admitted: time.Now()}, context: raftOperationContext{system: lctx.system, ref: lctx.self, sender: lctx.sender}}
			before, last := leader.node.hard, leader.node.sequence
			require.True(t, leader.prepareConfigurationOperation(op))
			require.Nil(t, op.proposal)
			require.Len(t, op.context.replies, 1)
			require.ErrorIs(t, op.context.replies[0].message.(RaftRuntimeConfigurationResult).Err, tc.want)
			require.Equal(t, before, leader.node.hard)
			require.Equal(t, last, leader.node.sequence)
		})
	}
	// 关闭/满队列仍回复同一种结果，不让内部管理调用挂起到Ask超时。
	a := &RaftActor{}
	ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 2)}}, self: &executionTestRef{}, sender: &executionTestRef{}}
	a.enqueueOperation(ctx, RaftRuntimeAdmitLearner{ID: 4, ExpectedVersion: 1})
	require.ErrorIs(t, operationReply(t, ctx).(RaftRuntimeConfigurationResult).Err, ErrRaftRuntimeClosed)
}

func admissionCheckpointFixture(t testing.TB, count int) (RaftConfig, *raftConfigurationProgress, *Store) {
	t.Helper()
	initial, err := normalizeRaftConfig(RaftConfig{GroupID: "admission-checkpoint", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-1:9101"}}})
	require.NoError(t, err)
	members := append([]RegisteredMember(nil), initial.Registration...)
	for id := 2; id <= count+1; id++ {
		members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
	}
	var store Store
	consume := func(command Command) {
		result, err := store.Apply(store.Index()+1, command)
		require.NoError(t, err)
		require.True(t, result.Applied)
	}
	consume(memberRegistration(t, 0, members...))
	p := &raftConfigurationProgress{stable: initial}
	p.stable.Version = uint64(count + 1)
	for _, member := range members[1:] {
		command, err := store.PrepareLearnerReservation(initial, member.ID)
		require.NoError(t, err)
		consume(command)
		r, _ := decodeLearnerReservation(command.Value)
		p.stable.Learners = append(p.stable.Learners, member.ID)
		p.admitted = append(p.admitted, raftLearnerAdmission{change: raftConfigurationChange{Version: member.ID}, reservation: r, revision: store.Index(), term: 1, request: member.ID})
	}
	for i := range p.admitted {
		p.admitted[i].applied = store.Index()
		consume(Command{})
		p.admitted[i].index = store.Index()
	}
	return initial, p, &store
}

func TestLearnerAdmission_MaximumCheckpointAndMalformedHistory(t *testing.T) {
	initial, p, store := admissionCheckpointFixture(t, maxRaftMembers-1)
	data := encodeRaftCheckpointConfiguration(p)
	require.Less(t, len(data)+raftSnapshotHeaderBytes, SnapshotChunkBytes)
	decoded, err := decodeRaftCheckpointConfiguration(data, initial, store.Index())
	require.NoError(t, err)
	require.Len(t, decoded.admitted, maxRaftMembers-1)
	require.NoError(t, checkAdmissionSnapshot(initial, store, decoded))
	for _, mutate := range []func([]byte){
		func(b []byte) { binary.LittleEndian.PutUint32(b[8:], ^uint32(0)) },
		func(b []byte) { binary.LittleEndian.PutUint32(b[12:], 0) },
		func(b []byte) { binary.LittleEndian.PutUint32(b[12:], maxRaftMembers+1) },
		func(b []byte) {
			position := 16 + int(binary.LittleEndian.Uint32(b[8:]))
			binary.LittleEndian.PutUint32(b[position:], ^uint32(0))
		},
		func(b []byte) {
			position := 16 + int(binary.LittleEndian.Uint32(b[8:])) + 4
			binary.LittleEndian.PutUint64(b[position:], store.Index()+1)
		},
	} {
		copy := bytes.Clone(data)
		mutate(copy)
		_, err := decodeRaftCheckpointConfiguration(copy, initial, store.Index())
		require.Error(t, err)
	}
}

// BenchmarkLearnerAdmission_Checkpoint 测量配置元数据解码和跨业务预留核对，不含快照I/O或网络。
func BenchmarkLearnerAdmission_Checkpoint(b *testing.B) {
	for _, count := range []int{1, maxRaftMembers - 1} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			initial, p, store := admissionCheckpointFixture(b, count)
			data := encodeRaftCheckpointConfiguration(p)
			b.ReportAllocs()
			for b.Loop() {
				decoded, err := decodeRaftCheckpointConfiguration(data, initial, store.Index())
				if err != nil {
					b.Fatal(err)
				}
				if err := checkAdmissionSnapshot(initial, store, decoded); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func FuzzLearnerAdmission_Checkpoint(f *testing.F) {
	initial, p, store := admissionCheckpointFixture(f, 1)
	f.Add(encodeRaftCheckpointConfiguration(p), store.Index())
	f.Add([]byte{}, uint64(0))
	f.Fuzz(func(t *testing.T, data []byte, index uint64) {
		if len(data) > maxRaftCheckpointConfigurationBytes+1 {
			return
		}
		decoded, err := decodeRaftCheckpointConfiguration(data, initial, index)
		if err == nil {
			require.True(t, bytes.Equal(data, encodeRaftCheckpointConfiguration(decoded)))
		}
	})
}
