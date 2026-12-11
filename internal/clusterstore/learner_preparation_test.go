package clusterstore

import (
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func preparationDriver(t *testing.T) (*RaftActor, *operationTestContext) {
	t.Helper()
	n, store, _ := bootstrapSource(t)
	return preparationDriverFrom(t, n, store)
}

func preparationDriverFrom(t *testing.T, n *RaftNode, store *Store) (*RaftActor, *operationTestContext) {
	t.Helper()
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "prepare.wal"), n.config)
	require.NoError(t, err)
	entries, err := n.Committed(0)
	require.NoError(t, err)
	hard := n.hard
	hard.Vote = 0
	require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: entries}))
	require.NoError(t, storage.Save(RaftUpdate{HardState: n.hard}))
	n.storage = storage
	ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 1024)}, notifications: make(chan vivid.Message, 1024)}, self: &executionTestRef{}, sender: &executionTestRef{}}
	a := &RaftActor{node: n, storage: storage, opts: RaftActorOptions{Config: n.config}, store: store, applied: store.Index(), lifetime: &raftActorLifetime{}, operations: &raftActorOperations{}, pending: make(map[uint64]*raftWrite), readPending: make(map[uint64]*raftWrite)}
	a.operations.status = a.runtimeStatus()
	t.Cleanup(func() {
		if op := a.operations.active; op != nil {
			<-op.done
		}
		if a.node != nil {
			ctx.message = new(vivid.OnKill)
			a.OnReceive(ctx)
		}
		storage.Close()
	})
	return a, ctx
}

func preparationResult(t *testing.T, ctx *operationTestContext) RaftRuntimeLearnerPreparation {
	t.Helper()
	for count := 0; count < 100; count++ {
		if result, ok := operationReply(t, ctx).(RaftRuntimeLearnerPreparation); ok {
			return result
		}
	}
	t.Fatal("未收到准备结果")
	return RaftRuntimeLearnerPreparation{}
}

func TestLearnerPreparation_AutomaticAndIdempotent(t *testing.T) {
	a, ctx := preparationDriver(t)
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	r := preparationResult(t, ctx)
	require.NoError(t, r.Err)
	require.Equal(t, RaftLearnerReserved, r.Phase)
	require.EqualValues(t, 3, r.RegistrationRevision)
	require.EqualValues(t, 4, r.ReservationRevision)
	require.Equal(t, r.ReservationRevision, r.Index)
	require.False(t, a.node.member(5))
	require.Nil(t, a.learnerPreparation)
	last, _ := a.storage.LastIndex()
	image := raftJournalImage(t, a.storage)
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	again := preparationResult(t, ctx)
	require.NoError(t, again.Err)
	require.Zero(t, again.Index, "已准备的同一身份不新增日志")
	require.Equal(t, r.Config, again.Config)
	require.Equal(t, image, raftJournalImage(t, a.storage))
	// 单纯登记过的目标直接进入预留阶段，不重复改写完整登记表。
	ctx.message = RaftRuntimePrepareLearner{ID: 4, Address: "node-d:9104"}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	other := preparationResult(t, ctx)
	require.NoError(t, other.Err)
	require.Equal(t, r.RegistrationRevision, other.RegistrationRevision)
	require.Equal(t, last+1, other.ReservationRevision)
	ctx.message = RaftRuntimeLearnerPreparationRequest{ID: 5}
	a.OnReceive(ctx)
	query := preparationResult(t, ctx)
	require.NoError(t, query.Err)
	require.Equal(t, r.Config, query.Config)
	query.Config.Voters[0] = 99
	require.EqualValues(t, 1, a.node.config.Voters[0])
}

func TestLearnerPreparation_TimeoutAndContinue(t *testing.T) {
	a, ctx := preparationDriver(t)
	gate := &storageSyncGate{journalFile: a.storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
	a.storage.journal.file = gate
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	ctx.message = RaftRuntimeLearnerPreparationRequest{ID: 5}
	a.OnReceive(ctx)
	query := preparationResult(t, ctx)
	require.NoError(t, query.Err)
	require.Equal(t, RaftLearnerUnregistered, query.Phase, "刷盘期间仅查询已应用状态")
	a.learnerPreparation.started = time.Now().Add(-time.Minute)
	a.checkLearnerPreparation(ctx)
	unknown := preparationResult(t, ctx)
	require.ErrorIs(t, unknown.Err, ErrRaftOutcomeUnknown)
	require.ErrorIs(t, unknown.Err, ErrRaftExecutionTimeout)
	require.Positive(t, unknown.Index)
	close(gate.resume)
	finishConfigurationOperations(t, a, ctx)
	require.Equal(t, RaftLearnerRegistered, a.learnerPreparationStatus(5).Phase)
	require.Empty(t, ctx.system.box.replies, "结束等待后不能再回复成功")
	// 只有登记已完成时重启，后续准备须从持久状态继续，不能依赖旧等待者。
	require.NoError(t, a.node.Compact(a.store.Snapshot()))
	path, config := a.storage.path, a.opts.Config
	require.NoError(t, a.storage.Close())
	disk, err := OpenRaftStorage(path, config)
	require.NoError(t, err)
	defer disk.Close()
	a.storage = disk
	a.node, err = NewRaftNode(disk)
	require.NoError(t, err)
	_, err = a.node.Campaign()
	require.NoError(t, err)
	a.store, err = replayRaftStore(a.node, &Store{}, nil)
	require.NoError(t, err)
	a.applied = a.store.Index()
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	r := preparationResult(t, ctx)
	require.NoError(t, r.Err)
	require.Equal(t, unknown.Index, r.RegistrationRevision)
	require.Greater(t, r.ReservationRevision, unknown.Index)
}

func TestLearnerPreparation_ConflictConsumesStage(t *testing.T) {
	a, ctx := preparationDriver(t)
	members, revision, err := a.store.RegisteredMembers()
	require.NoError(t, err)
	members = append(members, RegisteredMember{ID: 5, Address: "node-e:9105"})
	command := memberRegistration(t, revision+1, members...) // 保留合法格式，故意使用不能应用的CAS版本。
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	last, _ := a.storage.LastIndex()
	require.NoError(t, a.node.save(a.node.hard, []RaftEntry{{Index: last + 1, Term: a.node.hard.Term, Data: data}}))
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	require.Equal(t, last+1, a.learnerPreparation.index)
	hard := a.node.hard
	hard.Commit = last + 1
	require.NoError(t, a.node.save(hard, nil))
	a.apply(ctx)
	a.checkLearnerPreparation(ctx)
	r := preparationResult(t, ctx)
	require.ErrorIs(t, r.Err, ErrMemberRegistrationConflict)
	require.Equal(t, RaftLearnerUnregistered, r.Phase)
	require.Equal(t, last+1, a.applied)
	require.Nil(t, a.learnerPreparation)
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	r = preparationResult(t, ctx)
	require.NoError(t, r.Err)
	require.Equal(t, RaftLearnerReserved, r.Phase)
}

func TestLearnerPreparation_ReuseUncommittedAndLeadershipLoss(t *testing.T) {
	a, ctx := preparationDriver(t)
	command, err := a.store.PrepareLearnerReservation(a.opts.Config, 4)
	require.NoError(t, err)
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	last, _ := a.storage.LastIndex()
	require.NoError(t, a.node.save(a.node.hard, []RaftEntry{{Index: last + 1, Term: a.node.hard.Term, Data: data}}))
	image := raftJournalImage(t, a.storage)
	ctx.message = RaftRuntimePrepareLearner{ID: 4, Address: "node-d:9104"}
	a.OnReceive(ctx)
	require.Nil(t, a.operations.active)
	require.True(t, a.learnerPreparation.pending)
	require.Equal(t, last+1, a.learnerPreparation.index)
	require.Equal(t, image, raftJournalImage(t, a.storage))
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	require.ErrorIs(t, preparationResult(t, ctx).Err, ErrLearnerPreparationInProgress)
	a.node.follow(0)
	a.checkLearnerPreparation(ctx)
	r := preparationResult(t, ctx)
	require.ErrorIs(t, r.Err, ErrRaftNotLeader)
	require.ErrorIs(t, r.Err, ErrRaftOutcomeUnknown)
	require.Equal(t, last+1, r.Index)
	// 同一日志已保存，重新取得Leader后仍沿用，不因前一个等待者结束而重发。
	a.node.role = RaftLeader
	ctx.message = RaftRuntimePrepareLearner{ID: 4, Address: "node-d:9104"}
	a.OnReceive(ctx)
	require.Equal(t, image, raftJournalImage(t, a.storage))
	hard := a.node.hard
	hard.Commit = last + 1 // 单投票组由本地持久化即可满足多数派。
	require.NoError(t, a.node.save(hard, nil))
	a.apply(ctx)
	a.checkLearnerPreparation(ctx)
	r = preparationResult(t, ctx)
	require.NoError(t, r.Err)
	require.Equal(t, RaftLearnerReserved, r.Phase)
}

func TestLearnerPreparation_RejectsAndStorageFailure(t *testing.T) {
	for _, m := range []RaftRuntimePrepareLearner{
		{ID: 0, Address: "node-e:9105"}, {ID: 1, Address: "node-e:9105"}, {ID: 5, Address: "0.0.0.0:9105"},
		{ID: 5, Address: "node-e:9105", Timeout: -1}, {ID: 4, Address: "wrong:9104"}, {ID: 5, Address: "node-a:9101"},
	} {
		t.Run(fmt.Sprint(m), func(t *testing.T) {
			a, ctx := preparationDriver(t)
			before := raftJournalImage(t, a.storage)
			ctx.message = m
			a.OnReceive(ctx)
			r := preparationResult(t, ctx)
			require.Error(t, r.Err)
			require.NotErrorIs(t, r.Err, ErrRaftOutcomeUnknown)
			require.Zero(t, r.Index)
			require.Equal(t, before, raftJournalImage(t, a.storage))
			require.Nil(t, a.learnerPreparation)
		})
	}
	a, ctx := preparationDriver(t)
	a.storage.journal.file = &failingJournalFile{journalFile: a.storage.journal.file, syncErr: io.ErrUnexpectedEOF}
	ctx.message = RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	r := preparationResult(t, ctx)
	require.ErrorIs(t, r.Err, ErrRaftOutcomeUnknown)
	require.ErrorIs(t, r.Err, io.ErrUnexpectedEOF)
	require.Positive(t, r.Index)
	require.Equal(t, RaftLearnerUnregistered, r.Phase)
	require.Nil(t, a.learnerPreparation)
	require.Nil(t, a.node)
}

func TestLearnerPreparation_RestartAndSuccessor(t *testing.T) {
	n, store, _ := bootstrapSuccessor(t, false)
	a, ctx := preparationDriverFrom(t, n, store)
	ctx.message = RaftRuntimePrepareLearner{ID: 6, Address: "node-f:9106"}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	r := preparationResult(t, ctx)
	require.NoError(t, r.Err)
	require.Equal(t, []uint64{1}, r.Config.Voters)
	require.EqualValues(t, 6, r.Config.NodeID)
	require.NoError(t, a.node.Compact(a.store.Snapshot()))
	path, config := a.storage.path, a.opts.Config
	require.NoError(t, a.storage.Close())
	disk, err := OpenRaftStorage(path, config)
	require.NoError(t, err)
	defer disk.Close()
	a.storage, a.node = disk, nil
	a.node, err = NewRaftNode(disk)
	require.NoError(t, err)
	a.store, err = replayRaftStore(a.node, &Store{}, nil)
	require.NoError(t, err)
	a.applied = a.store.Index()
	query := a.learnerPreparationStatus(6)
	require.NoError(t, query.Err)
	require.Equal(t, r.Config, query.Config)
	require.Equal(t, r.ReservationRevision, query.ReservationRevision)
	require.Nil(t, a.learnerPreparation)
}

func TestLearnerPreparation_QueueDeadlineAndClose(t *testing.T) {
	a, ctx := preparationDriver(t)
	before := raftJournalImage(t, a.storage)
	r := raftOperationRequest{message: RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105", Timeout: time.Second}, sender: ctx.sender, admitted: time.Now().Add(-time.Minute)}
	require.ErrorIs(t, r.expired(), ErrRaftExecutionTimeout)
	a.operations.queue[0], a.operations.count = r, 1
	a.nextOperation(ctx)
	result := preparationResult(t, ctx)
	require.ErrorIs(t, result.Err, ErrRaftExecutionTimeout)
	require.NotErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
	require.Equal(t, before, raftJournalImage(t, a.storage))
	// 关闭入口与队列满时也必须给查询和准备明确回执。
	closed := &RaftActor{}
	for _, message := range []vivid.Message{RaftRuntimePrepareLearner{ID: 5}, RaftRuntimeLearnerPreparationRequest{ID: 5}} {
		closed.enqueueOperation(ctx, message)
		require.ErrorIs(t, preparationResult(t, ctx).Err, ErrRaftRuntimeClosed)
	}
	closed.operations = &raftActorOperations{active: &raftOperation{}, count: maxRaftOperations}
	closed.enqueueOperation(ctx, RaftRuntimePrepareLearner{ID: 5, Address: "node-e:9105"})
	require.ErrorIs(t, preparationResult(t, ctx).Err, ErrRaftOperationCapacity)
	// 停止当前等待不撤销已经保存的阶段。
	command, err := a.store.PrepareLearnerReservation(a.opts.Config, 4)
	require.NoError(t, err)
	data, err := EncodeCommand(command)
	require.NoError(t, err)
	last, _ := a.storage.LastIndex()
	require.NoError(t, a.node.save(a.node.hard, []RaftEntry{{Index: last + 1, Term: a.node.hard.Term, Data: data}}))
	ctx.message = RaftRuntimePrepareLearner{ID: 4, Address: "node-d:9104"}
	a.OnReceive(ctx)
	ctx.message = new(vivid.OnKill)
	a.OnReceive(ctx)
	result = preparationResult(t, ctx)
	require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
	require.ErrorIs(t, result.Err, ErrRaftRuntimeClosed)
	require.Equal(t, last+1, result.Index)
	require.Nil(t, a.learnerPreparation)
}

// BenchmarkLearnerPreparation_Command 只测已登记目标的阶段选择和预留命令准备，不含提交或网络。
func BenchmarkLearnerPreparation_Command(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			initial, err := normalizeRaftConfig(RaftConfig{GroupID: "preparation-bench", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-1:9101"}}})
			require.NoError(b, err)
			members := append([]RegisteredMember(nil), initial.Registration...)
			for id := 2; id <= count; id++ {
				members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
			}
			var store Store
			_, err = store.Apply(1, memberRegistration(b, 0, members...))
			require.NoError(b, err)
			node, err := newRaftNode(&memoryRaftStorage{config: initial})
			require.NoError(b, err)
			a := &RaftActor{opts: RaftActorOptions{Config: initial}, node: node, store: &store, applied: 1, lifetime: &raftActorLifetime{}}
			m := RaftRuntimePrepareLearner{ID: uint64(count), Address: members[len(members)-1].Address}
			b.ReportAllocs()
			for b.Loop() {
				command, result := a.learnerPreparationCommand(m)
				if result.Err != nil || command.Operation != ReserveLearner {
					b.Fatal(result.Err)
				}
			}
		})
	}
}
