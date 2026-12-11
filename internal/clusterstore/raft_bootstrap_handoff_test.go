package clusterstore

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestRaftBootstrapHandoff_ReservationSurvivesRegistration(t *testing.T) {
	leader, target, ctx, _ := confirmationFixture(t)
	config, revision, err := leader.store.reservedRaftBootstrap(leader.opts.Config, 4)
	require.NoError(t, err)
	require.Equal(t, target.opts.Config, config)
	require.EqualValues(t, 3, revision)
	command := memberRegistration(t, 2, leader.opts.Config.Registration[0], RegisteredMember{ID: 4, Address: "node-d:9104"}, RegisteredMember{ID: 5, Address: "node-e:9105"})
	proposeCommand(t, leader.node, command)
	leader.store, err = replayRaftStore(leader.node, leader.store, nil)
	require.NoError(t, err)
	leader.applied = leader.store.Index()
	latest, err := leader.store.PrepareRaftBootstrap(leader.opts.Config, 4)
	require.NoError(t, err)
	require.NotEqual(t, config.Bootstrap, latest.Bootstrap, "按最新登记准备的身份不能替代原WAL身份")
	leader.bootstrap(ctx, 4)
	result := operationReply(t, ctx).(RaftRuntimeBootstrap)
	require.NoError(t, result.Err)
	require.Equal(t, config, result.Config)
	require.Equal(t, revision, result.ReservationRevision)
	require.EqualValues(t, 4, result.RegistrationRevision)
	require.Equal(t, leader.applied, result.Applied)
	require.False(t, result.Admitted)
	path := filepath.Join(t.TempDir(), "target.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	require.NoError(t, storage.Close())
	_, err = OpenRaftStorage(path, latest)
	require.ErrorIs(t, err, ErrRaftIdentity)
	storage, err = OpenRaftStorage(path, result.Config)
	require.NoError(t, err)
	require.NoError(t, storage.Close())
	// 每次查询均返回独立配置，调用方修改结果不能污染之后的交接。
	result.Config.Voters[0], result.Config.Registration[0].Address, result.Config.Bootstrap.Address = 99, "changed:9101", "changed:9104"
	leader.bootstrap(ctx, 4)
	again := operationReply(t, ctx).(RaftRuntimeBootstrap)
	require.Equal(t, config, again.Config)
	// 快照恢复后仍可重新取得相同身份，不依赖原管理调用或内存缓存。
	require.NoError(t, leader.node.Compact(leader.store.Snapshot()))
	restored, err := newRaftNode(leader.node.storage)
	require.NoError(t, err)
	store, err := replayRaftStore(restored, &Store{}, nil)
	require.NoError(t, err)
	again.Config, _, err = store.reservedRaftBootstrap(restored.config, 4)
	require.NoError(t, err)
	require.Equal(t, config, again.Config)
}

func TestRaftBootstrapHandoff_RejectsMissingAndInvalidBinding(t *testing.T) {
	source, store, _ := bootstrapSource(t)
	_, _, err := store.reservedRaftBootstrap(source.config, 4)
	require.ErrorIs(t, err, ErrInvalidRaftBootstrap, "只有登记不能导出交接身份")
	for _, tc := range []struct {
		name string
		edit func(*RaftActor, *uint64)
	}{
		{"zero", func(_ *RaftActor, id *uint64) { *id = 0 }},
		{"initial", func(_ *RaftActor, id *uint64) { *id = 1 }},
		{"unknown", func(_ *RaftActor, id *uint64) { *id = 8 }},
		{"group", func(a *RaftActor, _ *uint64) { a.opts.Config.GroupID = "other" }},
		{"runtime config", func(a *RaftActor, _ *uint64) { a.opts.Config.Version = 2 }},
		{"missing registration", func(a *RaftActor, _ *uint64) { delete(a.store.records, memberRegistrationKey) }},
		{"missing reservation", func(a *RaftActor, _ *uint64) { delete(a.store.records, learnerReservationKey(4)) }},
		{"unapplied", func(a *RaftActor, _ *uint64) { a.store.index = 2 }},
		{"bad reservation", func(a *RaftActor, _ *uint64) {
			a.store.records[learnerReservationKey(4)] = Record{Revision: 3, Value: []byte("invalid")}
		}},
		{"wrong target", func(a *RaftActor, _ *uint64) {
			r, _, err := a.store.LearnerReservation(4)
			require.NoError(t, err)
			r.ID = 5
			a.store.records[learnerReservationKey(4)] = Record{Revision: 3, Value: r.encode()}
		}},
		{"changed address", func(a *RaftActor, _ *uint64) {
			r, _, err := a.store.LearnerReservation(4)
			require.NoError(t, err)
			r.Address = "other:9104"
			a.store.records[learnerReservationKey(4)] = Record{Revision: 3, Value: r.encode()}
		}},
		{"wrong digest", func(a *RaftActor, _ *uint64) {
			r, _, err := a.store.LearnerReservation(4)
			require.NoError(t, err)
			r.RegistrationDigest[0] ^= 1
			a.store.records[learnerReservationKey(4)] = Record{Revision: 3, Value: r.encode()}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, ctx, _ := confirmationFixture(t)
			id := uint64(4)
			tc.edit(a, &id)
			hard, sequence := a.node.hard, a.node.sequence
			a.bootstrap(ctx, id)
			result := operationReply(t, ctx).(RaftRuntimeBootstrap)
			require.ErrorIs(t, result.Err, ErrInvalidRaftBootstrap)
			require.Equal(t, RaftConfig{}, result.Config)
			require.Zero(t, result.ReservationRevision)
			require.Equal(t, hard, a.node.hard)
			require.Equal(t, sequence, a.node.sequence)
		})
	}
}

func TestRaftBootstrapHandoff_UncommittedReservation(t *testing.T) {
	n, store, _ := bootstrapSource(t)
	command, err := store.PrepareLearnerReservation(n.config, 4)
	require.NoError(t, err)
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	last, err := n.storage.LastIndex()
	require.NoError(t, err)
	require.NoError(t, n.save(n.hard, []RaftEntry{{Index: last + 1, Term: n.hard.Term, Data: data}}))
	store, err = replayRaftStore(n, store, nil)
	require.NoError(t, err)
	_, _, err = store.reservedRaftBootstrap(n.config, 4)
	require.ErrorIs(t, err, ErrInvalidRaftBootstrap)
	hard := n.hard
	hard.Commit = last + 1
	require.NoError(t, n.save(hard, nil))
	_, _, err = store.reservedRaftBootstrap(n.config, 4)
	require.ErrorIs(t, err, ErrInvalidRaftBootstrap, "提交尚未应用也不能导出")
	store, err = replayRaftStore(n, store, nil)
	require.NoError(t, err)
	_, revision, err := store.reservedRaftBootstrap(n.config, 4)
	require.NoError(t, err)
	require.Equal(t, last+1, revision)
}

func TestRaftBootstrapHandoff_RolesDoNotChangeIdentity(t *testing.T) {
	leader, _, data := confirmedAdmission(t)
	_, _, ctx, _ := confirmationFixture(t)
	config, _, err := leader.store.reservedRaftBootstrap(leader.opts.Config, 4)
	require.NoError(t, err)
	_, _, err = leader.node.appendConfiguration(RaftEntryLearnerAdmission, data)
	require.NoError(t, err)
	leader.store, err = replayRaftStore(leader.node, leader.store, nil)
	require.NoError(t, err)
	leader.applied = leader.store.Index()
	leader.bootstrap(ctx, 4)
	result := operationReply(t, ctx).(RaftRuntimeBootstrap)
	require.NoError(t, result.Err)
	require.Equal(t, config, result.Config)
	require.True(t, result.Admitted)
	require.False(t, result.Removed)
	leader.replyLearnerPreparation(ctx, ctx.sender, leader.learnerPreparationStatus(4), true)
	prepared := operationReply(t, ctx).(vivid.CoordinationLearnerPreparation)
	require.Equal(t, vivid.CoordinationLearnerAdmitted, prepared.Phase)
	require.Nil(t, prepared.Bootstrap)
	_, _, err = leader.node.proposeConfiguration([]uint64{1}, nil)
	require.NoError(t, err)
	_, _, err = leader.node.completeConfiguration()
	require.NoError(t, err)
	leader.store, err = replayRaftStore(leader.node, leader.store, nil)
	require.NoError(t, err)
	leader.applied = leader.store.Index()
	leader.bootstrap(ctx, 4)
	result = operationReply(t, ctx).(RaftRuntimeBootstrap)
	require.NoError(t, result.Err)
	require.Equal(t, config, result.Config)
	require.True(t, result.Admitted)
	require.True(t, result.Removed)
	leader.replyLearnerPreparation(ctx, ctx.sender, leader.learnerPreparationStatus(4), true)
	prepared = operationReply(t, ctx).(vivid.CoordinationLearnerPreparation)
	require.Equal(t, vivid.CoordinationLearnerRemoved, prepared.Phase)
	require.Nil(t, prepared.Bootstrap)
	require.False(t, leader.node.bootstrapReplica(4), "取得历史身份不能重新启用已移除目标")
}

func TestRaftBootstrapHandoff_RuntimeAndPersistence(t *testing.T) {
	a, _, ctx, _ := confirmationFixture(t)
	a.operations = &raftActorOperations{status: a.runtimeStatus()}
	ctx.message = RaftRuntimeBootstrapRequest{ID: 4}
	a.OnReceive(ctx)
	result := operationReply(t, ctx).(RaftRuntimeBootstrap)
	require.NoError(t, result.Err)
	// 真实存储处于后台Sync时，交接查询只读取旧的已应用状态。
	driver, _, blocked, _ := confirmationFixture(t)
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "source.wal"), driver.node.config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	entries, err := driver.node.Committed(0)
	require.NoError(t, err)
	require.NoError(t, storage.Save(RaftUpdate{HardState: driver.node.hard, Entries: entries}))
	driver.storage, driver.node.storage = storage, storage
	driver.opts.MaxPendingExecutions = 1024
	driver.operations = &raftActorOperations{status: driver.runtimeStatus()}
	gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
	storage.journal.file = gate
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
		if driver.operations.active != nil {
			<-driver.operations.active.done
		}
	})
	blocked.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "blocked"}}
	driver.OnReceive(blocked)
	waitStorageSave(t, gate.entered)
	blocked.message = RaftRuntimeBootstrapRequest{ID: 4}
	driver.OnReceive(blocked)
	rejected := operationReply(t, blocked).(RaftRuntimeBootstrap)
	require.NoError(t, rejected.Err)
	require.Equal(t, result.Config, rejected.Config)
	require.EqualValues(t, 3, rejected.Applied)
	require.EqualValues(t, 3, driver.applied)
	close(gate.resume)
	receiveOperation(t, driver, blocked)
	for {
		if execution, ok := operationReply(t, blocked).(RaftRuntimeExecution); ok {
			require.NoError(t, execution.Err)
			break
		}
	}
	require.EqualValues(t, 4, driver.applied)
	// 关闭和队列满均返回明确错误，不丢弃管理请求。
	a = &RaftActor{}
	a.enqueueOperation(ctx, ctx.message)
	require.ErrorIs(t, operationReply(t, ctx).(RaftRuntimeBootstrap).Err, ErrRaftRuntimeClosed)
	a.operations = &raftActorOperations{active: &raftOperation{}, count: maxRaftOperations}
	a.enqueueOperation(ctx, ctx.message)
	require.ErrorIs(t, operationReply(t, ctx).(RaftRuntimeBootstrap).Err, ErrRaftOperationCapacity)
	// 普通串行队列仍识别同一查询，不因后台操作丢失请求。
	a, _, ctx, _ = confirmationFixture(t)
	a.operations = &raftActorOperations{active: &raftOperation{}, status: a.runtimeStatus()}
	a.enqueueOperation(ctx, RaftRuntimeBootstrapRequest{ID: 4})
	require.Equal(t, 1, a.operations.count)
	require.Equal(t, RaftRuntimeBootstrapRequest{ID: 4}, a.operations.queue[0].message)
}

// BenchmarkRaftBootstrap_Handoff 测量已应用预留的身份与原组联络信息导出，不含WAL或网络。
func BenchmarkRaftBootstrap_Handoff(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			initial := RaftConfig{GroupID: "handoff-bench", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-1:9101"}}}
			members := append([]RegisteredMember(nil), initial.Registration...)
			for id := 2; id <= count; id++ {
				members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
			}
			var store Store
			_, err := store.Apply(1, memberRegistration(b, 0, members...))
			require.NoError(b, err)
			command, err := store.PrepareLearnerReservation(initial, uint64(count))
			require.NoError(b, err)
			_, err = store.Apply(2, command)
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				config, revision, err := store.reservedRaftBootstrap(initial, uint64(count))
				if err != nil || revision != 2 || config.Bootstrap == nil {
					b.Fatal(err)
				}
			}
		})
	}
}
