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

	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func TestLearnerReservation_ImmutableBindingAndOwnership(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	command, err := store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	decoded, err := DecodeCommand(data)
	require.NoError(t, err)
	result := apply(t, store, decoded)
	require.Equal(t, Result{Applied: true, Revision: 3}, result)
	clear(data)
	reservation, index, err := store.LearnerReservation(4)
	require.NoError(t, err)
	require.EqualValues(t, 3, index)
	require.EqualValues(t, 2, reservation.RegistrationRevision)
	require.EqualValues(t, 4, reservation.ID)
	require.Equal(t, "node-d:9104", reservation.Address)
	require.Equal(t, source.cluster, reservation.Group)
	current := bytes.Clone(store.records[command.Key].Value)
	require.Equal(t, Result{Revision: 3}, apply(t, store, command), "重复预留消费位置但不改首次版本")
	changed := reservation
	changed.Address = "other:9104"
	conflict := command
	conflict.Value = changed.encode()
	result = apply(t, store, conflict)
	require.ErrorIs(t, result.Err, ErrLearnerReservationConflict)
	require.False(t, result.Applied)
	require.EqualValues(t, 3, result.Revision)
	require.EqualValues(t, 5, store.Index())
	require.Equal(t, current, store.records[command.Key].Value)
	clear(command.Value)
	reservation.Address = "changed:9104"
	actual, _, err := store.LearnerReservation(4)
	require.NoError(t, err)
	require.Equal(t, "node-d:9104", actual.Address)
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, store.Snapshot(), restored.Snapshot())
	require.Equal(t, store.reservations, restored.reservations)
	require.False(t, source.member(4), "状态机预留不能改变运行时成员资格")
	require.False(t, source.supportsConfiguration([]uint64{1}, []uint64{4}))
}

func TestLearnerReservation_RegistrationPreconditions(t *testing.T) {
	for _, mutate := range []func(*LearnerReservation){
		func(r *LearnerReservation) { r.ID = 5 },
		func(r *LearnerReservation) { r.Address = "wrong:9104" },
		func(r *LearnerReservation) { r.RegistrationRevision++ },
		func(r *LearnerReservation) { r.RegistrationRevision-- },
		func(r *LearnerReservation) { r.RegistrationDigest[0] ^= 1 },
	} {
		source, store, _ := bootstrapSource(t)
		command, err := store.PrepareLearnerReservation(source.config, 4)
		require.NoError(t, err)
		reservation, err := decodeLearnerReservation(command.Value)
		require.NoError(t, err)
		mutate(&reservation)
		command.Key, command.Value, command.ExpectedRevision = learnerReservationKey(reservation.ID), reservation.encode(), reservation.RegistrationRevision
		before := bytes.Clone(store.records[memberRegistrationKey].Value)
		result := apply(t, store, command)
		require.ErrorIs(t, result.Err, ErrLearnerReservationConflict)
		require.False(t, result.Applied)
		require.Zero(t, result.Revision)
		require.EqualValues(t, 3, store.Index())
		require.Equal(t, before, store.records[memberRegistrationKey].Value)
		require.Empty(t, store.reservations)
	}
	source, store, _ := bootstrapSource(t)
	command, err := store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	registration := memberRegistration(t, 2, source.config.Registration[0], RegisteredMember{ID: 4, Address: "node-d:9104"}, RegisteredMember{ID: 5, Address: "node-e:9105"})
	require.True(t, apply(t, store, registration).Applied)
	result := apply(t, store, command)
	require.ErrorIs(t, result.Err, ErrLearnerReservationConflict, "准备后登记更新，旧依据不能首次占位")
	command, err = store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	require.True(t, apply(t, store, command).Applied)
	registration.ExpectedRevision = 3
	require.True(t, apply(t, store, registration).Applied)
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	_, revision, err := restored.LearnerReservation(4)
	require.NoError(t, err)
	require.EqualValues(t, 5, revision, "后续追加登记不改预留绑定")
	for _, id := range []uint64{0, 1, 9} {
		_, err := store.PrepareLearnerReservation(source.config, id)
		require.Error(t, err)
	}
}

func TestLearnerReservation_ReservedKeysCodecAndCapacity(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	command, err := store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	for _, key := range []string{command.Key, learnerReservationPrefix, learnerReservationPrefix + "04", learnerReservationPrefix + "-4", learnerReservationPrefix + "18446744073709551616"} {
		for _, operation := range []Operation{Put, Delete} {
			_, err := EncodeCommand(Command{Operation: operation, Key: key})
			require.ErrorIs(t, err, ErrInvalidCommand)
		}
	}
	for size := range len(command.Value) {
		_, err := decodeLearnerReservation(command.Value[:size])
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	for _, mutate := range []func([]byte){
		func(data []byte) { data[0] ^= 1 },
		func(data []byte) { clear(data[8:40]) },
		func(data []byte) { clear(data[40:48]) },
		func(data []byte) { clear(data[48:56]) },
		func(data []byte) { clear(data[56:88]) },
		func(data []byte) { binary.LittleEndian.PutUint16(data[88:], 65535) },
		func(data []byte) { data[len(data)-1] = ' ' },
	} {
		value := bytes.Clone(command.Value)
		mutate(value)
		_, err := decodeLearnerReservation(value)
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	for _, mutate := range []func(*Command){
		func(c *Command) { c.Key += "0" },
		func(c *Command) { c.ExpectedRevision++ },
		func(c *Command) { c.Value = append(bytes.Clone(c.Value), 0) },
	} {
		copy := command
		mutate(&copy)
		_, err := store.Apply(store.Index()+1, copy)
		require.ErrorIs(t, err, ErrInvalidCommand)
		require.EqualValues(t, 2, store.Index(), "格式错误不消费应用位置")
	}
	store.bytes = maxStateBytes
	result := apply(t, store, command)
	require.ErrorIs(t, result.Err, ErrCapacity)
	require.Empty(t, store.reservations)
	_, revision, err := store.LearnerReservation(4)
	require.NoError(t, err)
	require.Zero(t, revision)
}

func TestLearnerReservation_RestoreCrossRecordConstraints(t *testing.T) {
	for _, mutate := range []func(*Store, Command){
		func(s *Store, c Command) { delete(s.records, memberRegistrationKey) },
		func(s *Store, c Command) { r := s.records[c.Key]; r.Revision = 2; s.records[c.Key] = r },
		func(s *Store, c Command) {
			r := s.records[memberRegistrationKey]
			r.Revision = 1
			s.records[memberRegistrationKey] = r
		},
		func(s *Store, c Command) {
			r := s.records[c.Key]
			r.Value = bytes.Clone(r.Value)
			r.Value[56] ^= 1
			s.records[c.Key] = r
		},
		func(s *Store, c Command) {
			r := s.records[c.Key]
			delete(s.records, c.Key)
			s.records[learnerReservationPrefix+"04"] = r
		},
		func(s *Store, c Command) {
			r, _ := decodeLearnerReservation(c.Value)
			r.ID, r.Address = 9, "unknown:9109"
			s.records[c.Key] = Record{Revision: 3, Value: r.encode()}
		},
	} {
		source, store, _ := bootstrapSource(t)
		command, err := store.PrepareLearnerReservation(source.config, 4)
		require.NoError(t, err)
		require.True(t, apply(t, store, command).Applied)
		mutate(store, command)
		// Snapshot重新计算摘要，拒绝原因必须是跨记录语义，不能仅靠校验和失败。
		_, err = Restore(store.Snapshot())
		require.ErrorIs(t, err, ErrInvalidSnapshot)
	}
}

func TestLearnerReservation_GroupConsistencyAndMaximum(t *testing.T) {
	initial := RaftConfig{GroupID: "reservation-limit", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-1:9101"}}}
	members := append([]RegisteredMember(nil), initial.Registration...)
	for id := 2; id <= maxRaftMembers; id++ {
		members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
	}
	members[len(members)-1].ID = ^uint64(0)
	var store Store
	require.True(t, apply(t, &store, memberRegistration(t, 0, members...)).Applied)
	for _, member := range members[1:] {
		command, err := store.PrepareLearnerReservation(initial, member.ID)
		require.NoError(t, err)
		require.True(t, apply(t, &store, command).Applied)
	}
	require.Len(t, store.reservations, maxRaftMembers-1)
	restored, err := Restore(store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, store.Snapshot(), restored.Snapshot())
	reservation, revision, err := restored.LearnerReservation(^uint64(0))
	require.NoError(t, err)
	require.Equal(t, ^uint64(0), reservation.ID)
	require.NotZero(t, revision)
	// 不同组不能各自向同一状态机写入预留，再产生无法恢复的混组快照。
	source, second, _ := bootstrapSource(t)
	registration := memberRegistration(t, 2, source.config.Registration[0], RegisteredMember{ID: 4, Address: "node-d:9104"}, RegisteredMember{ID: 5, Address: "node-e:9105"})
	require.True(t, apply(t, second, registration).Applied)
	first, err := second.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	require.True(t, apply(t, second, first).Applied)
	foreign := source.config
	foreign.GroupID = "foreign"
	command, err := second.PrepareLearnerReservation(foreign, 5)
	require.NoError(t, err)
	result := apply(t, second, command)
	require.ErrorIs(t, result.Err, ErrLearnerReservationConflict)
	require.Len(t, second.reservations, 1)
	_, err = Restore(second.Snapshot())
	require.NoError(t, err)
}

func TestLearnerReservation_UncommittedAndFailedWAL(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			seed, store, _ := bootstrapSource(t)
			command, err := store.PrepareLearnerReservation(seed.config, 4)
			require.NoError(t, err)
			data, err := EncodeCommand(command)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "node.wal")
			storage, err := CreateRaftStorage(path, seed.config)
			require.NoError(t, err)
			defer func() { storage.Close() }()
			entries, err := seed.Committed(0)
			require.NoError(t, err)
			require.NoError(t, storage.Save(RaftUpdate{HardState: seed.hard, Entries: entries}))
			if fail {
				storage.journal.file = &failingJournalFile{journalFile: storage.journal.file, syncErr: io.ErrUnexpectedEOF}
			}
			err = storage.Save(RaftUpdate{HardState: seed.hard, Entries: []RaftEntry{{Index: 3, Term: 1, Data: data}}})
			if fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, storage.Close())
			storage, err = OpenRaftStorage(path, seed.config)
			require.NoError(t, err)
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			restored, err := replayRaftStore(node, &Store{}, nil)
			require.NoError(t, err)
			_, revision, err := restored.LearnerReservation(4)
			require.NoError(t, err)
			require.Zero(t, revision, "落盘但未提交的预留不能进入状态机")
			require.Empty(t, restored.reservations)
			// 原未提交位置被后任期替换，恢复不能留下预留或键索引。
			require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Commit: 3}, Entries: []RaftEntry{{Index: 3, Term: 2}}}))
			node, err = NewRaftNode(storage)
			require.NoError(t, err)
			restored, err = replayRaftStore(node, restored, nil)
			require.NoError(t, err)
			require.Empty(t, restored.reservations)
		})
	}
}

func TestLearnerReservation_SnapshotIdentityFailurePreservesWAL(t *testing.T) {
	source, store, config := bootstrapSource(t)
	command, err := store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	require.True(t, apply(t, store, command).Applied)
	reservation, _ := decodeLearnerReservation(command.Value)
	reservation.Group[0] ^= 1
	store.records[command.Key] = Record{Revision: 3, Value: reservation.encode()}
	data := store.Snapshot()
	_, err = Restore(data)
	require.NoError(t, err, "完整业务格式合法，但不属于接收组")
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "target.wal"), config)
	require.NoError(t, err)
	defer storage.Close()
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1}}))
	before := raftJournalImage(t, storage)
	err = storage.InstallSnapshot(RaftSnapshot{Index: 3, Term: 1, Data: data})
	require.ErrorIs(t, err, ErrRaftIdentity)
	require.Equal(t, before, raftJournalImage(t, storage))
	require.Zero(t, storage.state.hard.Commit)
}

func TestLearnerReservation_MajorityBeforeApplication(t *testing.T) {
	initial := RaftConfig{GroupID: "reservation-majority", Voters: []uint64{1, 2, 3}, Registration: []RegisteredMember{{ID: 1, Address: "a:9101"}, {ID: 2, Address: "b:9102"}, {ID: 3, Address: "c:9103"}}}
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
	command, err := store.PrepareLearnerReservation(nodes[1].config, 4)
	require.NoError(t, err)
	data, err = EncodeCommand(command)
	require.NoError(t, err)
	index, out, err := nodes[1].Propose(data)
	require.NoError(t, err)
	// Leader本地追加，不送达任何复制应答，预留不能进入应用状态。
	store, err = replayRaftStore(nodes[1], store, nil)
	require.NoError(t, err)
	_, revision, err := store.LearnerReservation(4)
	require.NoError(t, err)
	require.Zero(t, revision)
	require.Less(t, nodes[1].hard.Commit, index)
	drainBootstrapReplication(t, nodes, out)
	for _, node := range nodes {
		restored, err := replayRaftStore(node, &Store{}, nil)
		require.NoError(t, err)
		_, revision, err := restored.LearnerReservation(4)
		require.NoError(t, err)
		require.Equal(t, index, revision)
		require.False(t, node.member(4))
	}
}

func TestLearnerReservation_RaftWALPublicationAndRecovery(t *testing.T) {
	seed, store, config := bootstrapSource(t)
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, seed.config)
	require.NoError(t, err)
	defer func() { storage.Close() }()
	entries, err := seed.Committed(0)
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: seed.hard, Entries: entries}))
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	store, err = replayRaftStore(node, store, nil)
	require.NoError(t, err)
	command, err := store.PrepareLearnerReservation(seed.config, 4)
	require.NoError(t, err)
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	proposal, err := node.prepareProposal(data)
	require.NoError(t, err)
	proposal.persist()
	_, revision, err := store.LearnerReservation(4)
	require.NoError(t, err)
	require.Zero(t, revision, "Sync完成尚未发布或应用")
	_, _, err = node.advanceProposal(proposal)
	require.NoError(t, err)
	store, err = replayRaftStore(node, store, nil)
	require.NoError(t, err)
	_, revision, err = store.LearnerReservation(4)
	require.NoError(t, err)
	require.Equal(t, proposal.index, revision)
	require.NoError(t, node.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, seed.config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	restored, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.Equal(t, store.Snapshot(), restored.Snapshot())
	require.False(t, node.member(4))
	require.False(t, node.supportsConfiguration([]uint64{1}, []uint64{4}))
	// 接收端自身使用引导身份恢复同一预留，仍保持非成员。
	receiver, err := CreateRaftStorage(filepath.Join(t.TempDir(), "receiver.wal"), config)
	require.NoError(t, err)
	defer receiver.Close()
	require.NoError(t, receiver.Save(RaftUpdate{HardState: RaftHardState{Term: node.hard.Term}}))
	snapshot, err := node.Snapshot()
	require.NoError(t, err)
	require.NoError(t, receiver.InstallSnapshot(snapshot))
	joined, err := NewRaftNode(receiver)
	require.NoError(t, err)
	_, err = replayRaftStore(joined, &Store{}, nil)
	require.NoError(t, err)
	status, err := joined.Status()
	require.NoError(t, err)
	require.True(t, status.Bootstrapping)
	require.False(t, status.Learner)
	require.Zero(t, joined.hard.Vote)
}

func TestLearnerReservation_GroupBoundaryAndControlCodec(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	command, err := store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	reservation, err := decodeLearnerReservation(command.Value)
	require.NoError(t, err)
	reservation.Group[0] ^= 1
	command.Value = reservation.encode()
	require.ErrorIs(t, checkLearnerReservationIdentity(source.config, command.Value), ErrRaftIdentity)
	driver := &RaftActor{node: source, store: store, lifetime: &raftActorLifetime{}, opts: RaftActorOptions{MaxPendingExecutions: 1}}
	ctx := &executionTestContext{sender: &executionTestRef{}}
	_, err = driver.executionData(ctx, RaftRuntimeExecute{Command: command}, time.Now())
	require.ErrorIs(t, err, ErrRaftIdentity)
	require.EqualValues(t, 2, source.hard.Commit, "错误组预留不能追加日志")
	command, err = store.PrepareLearnerReservation(source.config, 4)
	require.NoError(t, err)
	request := &RaftControlRequest{Group: source.cluster, Node: 1, Operation: RaftControlExecute, Command: command}
	w := serialization.NewWriter()
	require.NoError(t, request.Encode(w, request))
	var decoded RaftControlRequest
	require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
	require.Equal(t, command, decoded.Command)
	for _, result := range []Result{{Applied: true, Revision: 3}, {Revision: 3}, {Revision: 3, Err: ErrLearnerReservationConflict}} {
		response := &RaftControlResponse{Group: source.cluster, Node: 1, Operation: RaftControlExecute, Role: RaftLeader, Index: 4, Term: 1, Revision: result.Revision, Applied: result.Applied, result: controlError(result.Err)}
		if result.Applied {
			response.Index = 3
		}
		w := serialization.NewWriter()
		require.NoError(t, response.Encode(w, response))
		var actual RaftControlResponse
		require.NoError(t, actual.Decode(serialization.NewReader(w.Bytes()), &actual))
		require.Equal(t, result, actual.Execution().Result)
	}
}

// BenchmarkLearnerReservation 分别测量已应用登记的预留准备和单次首次应用，不含共识、WAL或网络。
func BenchmarkLearnerReservation(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		initial := RaftConfig{GroupID: "reservation-bench", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-1:9101"}}}
		members := append([]RegisteredMember(nil), initial.Registration...)
		for id := 2; id <= count; id++ {
			members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
		}
		var source Store
		_, err := source.Apply(1, memberRegistration(b, 0, members...))
		require.NoError(b, err)
		b.Run(fmt.Sprintf("prepare/%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				command, err := source.PrepareLearnerReservation(initial, uint64(count))
				if err != nil || command.Operation != ReserveLearner {
					b.Fatal(err)
				}
			}
		})
		command, err := source.PrepareLearnerReservation(initial, uint64(count))
		require.NoError(b, err)
		b.Run(fmt.Sprintf("apply/%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				// 每次使用独立目标map，登记负载只读复用；map创建与首次预留均计时。
				store := Store{index: 1, records: map[string]Record{memberRegistrationKey: source.records[memberRegistrationKey]}, bytes: source.bytes}
				result, err := store.Apply(2, command)
				if err != nil || !result.Applied || result.Err != nil {
					b.Fatal(err, result)
				}
			}
		})
	}
}

func FuzzLearnerReservation_Decode(f *testing.F) {
	seed := LearnerReservation{Group: sha256.Sum256([]byte("group")), ID: 4, RegistrationRevision: 2, RegistrationDigest: sha256.Sum256([]byte("registration")), Address: "node-d:9104"}
	f.Add(seed.encode())
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		reservation, err := decodeLearnerReservation(data)
		if err == nil {
			require.Equal(t, data, reservation.encode())
		}
	})
}
