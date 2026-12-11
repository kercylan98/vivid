package clusterstore

import (
	"errors"
	"io"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/stretchr/testify/require"
)

type operationTestMailbox struct {
	vivid.Mailbox
	replies chan vivid.Envelop
}

func (m *operationTestMailbox) Enqueue(envelop vivid.Envelop) { m.replies <- envelop }

type operationTestSystem struct {
	vivid.ActorSystem
	box           *operationTestMailbox
	notifications chan vivid.Message
}

func (s *operationTestSystem) ResolveMailbox(vivid.ActorRef) vivid.Mailbox { return s.box }
func (s *operationTestSystem) Tell(_ vivid.ActorRef, message vivid.Message) {
	s.notifications <- message
}

type operationTestContext struct {
	vivid.ActorContext
	system    *operationTestSystem
	message   vivid.Message
	sender    vivid.ActorRef
	self      vivid.ActorRef
	scheduler vivid.Scheduler
}

func (c *operationTestContext) System() vivid.ActorSystem   { return c.system }
func (c *operationTestContext) Message() vivid.Message      { return c.message }
func (c *operationTestContext) Sender() vivid.ActorRef      { return c.sender }
func (c *operationTestContext) Ref() vivid.ActorRef         { return c.self }
func (c *operationTestContext) Scheduler() vivid.Scheduler  { return c.scheduler }
func (c *operationTestContext) Reply(message vivid.Message) { c.Tell(c.sender, message) }
func (c *operationTestContext) Tell(ref vivid.ActorRef, message vivid.Message) {
	c.system.box.Enqueue(mailbox.NewEnvelop(false, c.self, ref, message))
}

func newOperationDriver(t *testing.T) (*RaftActor, *operationTestContext, *storageSyncGate, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "operations.wal")
	config := RaftConfig{GroupID: "operations", NodeID: 1, Voters: []uint64{1}}
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	ctx := &operationTestContext{system: &operationTestSystem{box: &operationTestMailbox{replies: make(chan vivid.Envelop, 2048)}, notifications: make(chan vivid.Message, 2048)}, sender: &executionTestRef{}, self: &executionTestRef{}}
	driver := &RaftActor{opts: RaftActorOptions{Config: config, MaxPendingExecutions: 1024, MaxPendingReads: 1024}, node: node, storage: storage, store: &Store{}, lifetime: &raftActorLifetime{}}
	driver.apply(ctx)
	group, err := RaftControlGroup(config)
	require.NoError(t, err)
	driver.operations = &raftActorOperations{status: driver.runtimeStatus(), group: group}
	gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
	storage.journal.file = gate
	var released sync.Once
	t.Cleanup(func() {
		released.Do(func() {
			select {
			case <-gate.resume:
			default:
				close(gate.resume)
			}
		})
		ctx.message = new(vivid.OnKill)
		driver.OnReceive(ctx)
		require.NoError(t, storage.Close())
	})
	return driver, ctx, gate, path
}

func receiveOperation(t *testing.T, driver *RaftActor, ctx *operationTestContext) {
	t.Helper()
	select {
	case message := <-ctx.system.notifications:
		ctx.message = message
		driver.OnReceive(ctx)
	case <-time.After(3 * time.Second):
		t.Fatal("后台操作没有返回完成通知")
	}
}

func operationReply(t *testing.T, ctx *operationTestContext) vivid.Message {
	t.Helper()
	select {
	case envelop := <-ctx.system.box.replies:
		require.Same(t, ctx.self, envelop.Sender(), "后台回复保留协调 Actor 发送方")
		return envelop.Message()
	case <-time.After(3 * time.Second):
		t.Fatal("未收到操作回执")
		return nil
	}
}

func TestRaftOperations_SlowSyncAndQueuedTimeout(t *testing.T) {
	t.Run("atomic append and commit", func(t *testing.T) {
		driver, ctx, gate, _ := newOperationDriver(t)
		ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "first", Value: []byte("one")}, Timeout: 40 * time.Millisecond}
		driver.OnReceive(ctx)
		select {
		case <-gate.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("未进入真实 WAL 刷盘")
		}
		ctx.message = CoordinationStatusRequest{}
		driver.OnReceive(ctx)
		status := operationReply(t, ctx).(vivid.CoordinationStatus)
		require.EqualValues(t, 1, status.Commit, "刷盘前状态查询只能返回上次完成的状态")
		ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "expired"}, Timeout: time.Millisecond}
		driver.OnReceive(ctx)
		ctx.message = RaftRuntimeGet{Key: "first", Timeout: time.Millisecond}
		driver.OnReceive(ctx)
		ctx.message = &RaftControlRequest{Group: driver.operations.group, Node: 1, Operation: RaftControlExecute, Command: Command{Operation: Put, Key: "remote-expired"}, Timeout: time.Millisecond}
		driver.OnReceive(ctx)
		ctx.message = RaftRuntimeStatusRequest{}
		driver.OnReceive(ctx)
		local := operationReply(t, ctx).(RaftRuntimeStatus)
		require.True(t, local.Busy)
		require.Equal(t, 3, local.QueuedOperations)
		require.EqualValues(t, 1, local.Commit)
		// 独立等待方的超时只结束等待；不借固定睡眠推断 Sync 是否完成。
		wait := future.NewFuture[vivid.Message](nil, 50*time.Millisecond, nil)
		require.ErrorIs(t, wait.Wait(), vivid.ErrorFutureTimeout)
		require.Empty(t, ctx.system.box.replies, "在途调用不能在刷盘前发布成功")
		close(gate.resume)
		receiveOperation(t, driver, ctx)
		first := operationReply(t, ctx).(RaftRuntimeExecution)
		require.ErrorIs(t, first.Err, ErrRaftOutcomeUnknown)
		require.ErrorIs(t, first.Err, ErrRaftExecutionTimeout)
		expired := operationReply(t, ctx).(RaftRuntimeExecution)
		require.ErrorIs(t, expired.Err, ErrRaftExecutionTimeout)
		require.NotErrorIs(t, expired.Err, ErrRaftOutcomeUnknown, "未开始的过期排队请求不追加日志")
		require.Zero(t, expired.Index)
		require.ErrorIs(t, operationReply(t, ctx).(RaftRuntimeRecord).Err, ErrRaftReadTimeout)
		remote := operationReply(t, ctx).(*RaftControlResponse)
		require.True(t, remote.valid())
		require.ErrorIs(t, remote.Execution().Err, ErrRaftExecutionTimeout)
		require.NotErrorIs(t, remote.Execution().Err, ErrRaftOutcomeUnknown)
		require.Nil(t, driver.operations.active)
		require.Zero(t, driver.operations.bytes)
		require.EqualValues(t, 2, driver.operations.status.Applied)
		last, err := driver.storage.LastIndex()
		require.NoError(t, err)
		require.EqualValues(t, 2, last)
		_, exists := driver.store.Get("first")
		require.True(t, exists)
	})
}

func TestRaftOperations_CapacityAndStop(t *testing.T) {
	for _, byBytes := range []bool{false, true} {
		t.Run(map[bool]string{false: "count", true: "bytes"}[byBytes], func(t *testing.T) {
			driver, ctx, gate, path := newOperationDriver(t)
			ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "first"}, Timeout: time.Minute}
			driver.OnReceive(ctx)
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("未进入刷盘")
			}
			limit := maxRaftOperations - 1
			value := []byte(nil)
			if byBytes {
				value = make([]byte, maxValueBytes)
				limit = (maxRaftOperationBytes - len("first")) / (len(value) + len("queued"))
			}
			for range limit {
				ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "queued", Value: value}, Timeout: time.Minute}
				driver.OnReceive(ctx)
			}
			require.Equal(t, limit, driver.operations.count)
			// 拒绝必须保留“未提案”的确定性，不伪装成未知结果。
			driver.OnReceive(ctx)
			rejected := operationReply(t, ctx).(RaftRuntimeExecution)
			require.ErrorIs(t, rejected.Err, ErrRaftExecutionCapacity)
			require.NotErrorIs(t, rejected.Err, ErrRaftOutcomeUnknown)
			require.LessOrEqual(t, driver.operations.bytes, uint64(maxRaftOperationBytes))
			// 即使请求额度已满，写出完成与计时通知仍保留，重复通知不增长队列。
			write := &raftWrite{}
			for range 3 {
				ctx.message = raftWriteDone{lifetime: driver.lifetime, write: write}
				driver.OnReceive(ctx)
				ctx.message = raftActorTick{lifetime: driver.lifetime}
				driver.OnReceive(ctx)
			}
			require.Len(t, driver.operations.writes, 1)
			require.NotNil(t, driver.operations.tick)
			// OnKill 可以等待后台 I/O；独立 Stop 调用方的等待预算不授权提前关闭 WAL。
			ctx.message = new(vivid.OnKill)
			stopped := make(chan struct{})
			go func() { defer close(stopped); driver.OnReceive(ctx) }()
			wait := future.NewFuture[vivid.Message](nil, 40*time.Millisecond, nil)
			require.ErrorIs(t, wait.Wait(), vivid.ErrorFutureTimeout)
			select {
			case <-stopped:
				t.Fatal("在途刷盘尚未结束就完成停止")
			default:
			}
			_, err := OpenRaftStorage(path, driver.opts.Config)
			require.ErrorIs(t, err, ErrJournalInUse, "等待期间仍持有 WAL 独占锁")
			close(gate.resume)
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("刷盘结束后停止没有完成")
			}
			first := operationReply(t, ctx).(RaftRuntimeExecution)
			require.NoError(t, first.Err)
			for range limit {
				require.ErrorIs(t, operationReply(t, ctx).(RaftRuntimeExecution).Err, ErrRaftRuntimeClosed)
			}
			require.Zero(t, driver.operations.bytes)
			require.Zero(t, driver.operations.count)
			require.Empty(t, driver.operations.writes)
			require.Nil(t, driver.operations.tick)
			receiveOperation(t, driver, ctx) // 迟到完成不能重新打开运行时。
			recovered, err := OpenRaftStorage(path, driver.opts.Config)
			require.NoError(t, err)
			defer recovered.Close()
			last, err := recovered.LastIndex()
			require.NoError(t, err)
			require.EqualValues(t, 2, last, "停止时未开始的排队请求不可写入")
		})
	}
}

func TestRaftOperations_QueuedPayloadAndCompletionIdentity(t *testing.T) {
	driver, ctx, gate, _ := newOperationDriver(t)
	ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "first"}}
	driver.OnReceive(ctx)
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("未进入刷盘")
	}
	value := []byte("original")
	request := &RaftControlRequest{Group: driver.operations.group, Node: 1, Operation: RaftControlExecute, Command: Command{Operation: Put, Key: "copy", Value: value}}
	ctx.message = request
	driver.OnReceive(ctx)
	value[0] = 'x'
	request.Command.Key = "changed"
	close(gate.resume)
	var completed vivid.Message
	select {
	case completed = <-ctx.system.notifications:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到完成通知")
	}
	ctx.message = completed
	driver.OnReceive(ctx)
	first := operationReply(t, ctx).(RaftRuntimeExecution)
	require.NoError(t, first.Err)
	active := driver.operations.active
	require.NotNil(t, active)
	driver.OnReceive(ctx) // 重放旧完成不能读取仍在后台操作的 Raft 状态。
	require.Same(t, active, driver.operations.active)
	receiveOperation(t, driver, ctx)
	result := operationReply(t, ctx).(*RaftControlResponse)
	require.NoError(t, result.Err())
	require.True(t, result.Applied)
	record, exists := driver.store.Get("copy")
	require.True(t, exists)
	require.Equal(t, []byte("original"), record.Value)
	_, exists = driver.store.Get("changed")
	require.False(t, exists)
	// 新实例的后台状态未登记旧完成；重复启动同样不替换已有交接状态。
	ctx.message = new(vivid.OnLaunch)
	driver.OnReceive(ctx)
	require.Nil(t, driver.operations.active)
	require.Empty(t, ctx.system.box.replies)
}

type failingOperationStorage struct {
	raftNodeStorage
	mode string
}

func (s failingOperationStorage) Save(RaftUpdate) error {
	if s.mode == "panic" {
		panic("storage failed")
	}
	if s.mode == "goexit" {
		runtime.Goexit()
	}
	return io.ErrUnexpectedEOF
}

func TestRaftOperations_Failure(t *testing.T) {
	for _, mode := range []string{"error", "panic", "goexit"} {
		t.Run(mode, func(t *testing.T) {
			driver, ctx, _, path := newOperationDriver(t)
			driver.node.storage = failingOperationStorage{raftNodeStorage: driver.storage, mode: mode}
			ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "first"}}
			driver.OnReceive(ctx)
			receiveOperation(t, driver, ctx)
			result := operationReply(t, ctx).(RaftRuntimeExecution)
			require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
			require.Error(t, driver.operations.status.Err)
			if mode == "error" {
				require.True(t, errors.Is(result.Err, io.ErrUnexpectedEOF))
			}
			require.Nil(t, driver.node)
			require.Empty(t, ctx.system.box.replies, "失败回执只发布一次")
			recovered, err := OpenRaftStorage(path, driver.opts.Config)
			require.NoError(t, err)
			require.NoError(t, recovered.Close())
		})
	}
}

func TestRaftOperations_StorageSaveInterrupted(t *testing.T) {
	for _, mode := range []string{"panic", "goexit"} {
		t.Run(mode, func(t *testing.T) {
			driver, ctx, gate, path := newOperationDriver(t)
			storage := driver.storage
			storage.journal.file = interruptedSaveFile{journalFile: gate.journalFile, mode: mode}
			ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "unknown"}}
			driver.OnReceive(ctx)
			receiveOperation(t, driver, ctx)
			result := operationReply(t, ctx).(RaftRuntimeExecution)
			require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
			require.Error(t, driver.operations.status.Err)
			require.Nil(t, driver.node)
			require.Nil(t, storage.pending, "异常执行退出后也须完成存储所有权交接")
			require.Empty(t, ctx.system.box.replies)
			recovered, err := OpenRaftStorage(path, driver.opts.Config)
			require.NoError(t, err, "后台退出不遗留节点目录锁")
			require.EqualValues(t, 2, recovered.state.hard.Commit, "未确认的完整合并批次可在恢复时存在")
			require.NoError(t, recovered.Close())
		})
	}
}
