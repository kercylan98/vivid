package clusterstore

import (
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

type storageSyncGate struct {
	journalFile
	entered chan struct{}
	resume  chan struct{}
	count   atomic.Int32
	blockAt int32
	failure error
}

func (f *storageSyncGate) Sync() error {
	blocked := f.count.Add(1) == f.blockAt
	if blocked {
		close(f.entered)
		<-f.resume
	}
	if err := f.journalFile.Sync(); err != nil {
		return err
	}
	if blocked {
		return f.failure
	}
	return nil
}

type slowStorageContext struct {
	*executionTestContext
	request *future.Future[vivid.Message]
}

func (c *slowStorageContext) Tell(ref vivid.ActorRef, message vivid.Message) {
	c.executionTestContext.Tell(ref, message)
	c.request.EnqueueMessage(message)
}

// TestRaftStorageMetrics_SlowSync 固定阻塞真实 WAL 刷盘，不用睡眠假定写入尚未完成。
// 调用方超时后仍可能提交；指标能在协调线程阻塞时独立读取，不能提前发布成功。
func TestRaftStorageMetrics_SlowSync(t *testing.T) {
	for _, tc := range []struct {
		name    string
		voters  []uint64
		blockAt int32
		failure error
	}{
		{name: "single append and commit", voters: []uint64{1}, blockAt: 1},
		{name: "single append and commit error", voters: []uint64{1}, blockAt: 1, failure: io.ErrUnexpectedEOF},
		{name: "quorum append", voters: []uint64{1, 2, 3}, blockAt: 1},
		{name: "quorum commit", voters: []uint64{1, 2, 3}, blockAt: 2},
		{name: "quorum append error", voters: []uint64{1, 2, 3}, blockAt: 1, failure: io.ErrUnexpectedEOF},
		{name: "quorum commit error", voters: []uint64{1, 2, 3}, blockAt: 2, failure: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "node.wal")
			config := RaftConfig{GroupID: "slow-storage", NodeID: 1, Voters: tc.voters}
			storage, err := CreateRaftStorage(path, config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, storage.Close()) })
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			campaignStorageNode(t, node)
			driver := &RaftActor{node: node, store: &Store{}, lifetime: &raftActorLifetime{}, opts: RaftActorOptions{MaxPendingExecutions: 3}}
			base := &executionTestContext{sender: &executionTestRef{}}
			driver.apply(base)
			store := driver.store
			collector := metrics.NewDefaultMetrics()
			observer, err := observability.New(observability.Options{Mode: observability.Diagnostics})
			require.NoError(t, err)
			measuredStorage := newRaftStorageMetrics(storage, collector)
			measuredStorage.observation = observer
			node.storage = measuredStorage
			gate := &storageSyncGate{journalFile: storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: tc.blockAt, failure: tc.failure}
			storage.journal.file = gate
			var release sync.Once
			done := make(chan struct{})
			t.Cleanup(func() {
				release.Do(func() { close(gate.resume) })
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Error("持久化任务未退出")
				}
			})
			admitted := time.Now()
			request := future.NewFuture[vivid.Message](nil, 50*time.Millisecond, nil)
			ctx := &slowStorageContext{executionTestContext: base, request: request}
			var replicationErr error
			go func() {
				defer close(done)
				driver.execute(ctx, RaftRuntimeExecute{Command: Command{Operation: Put, Key: "owner", Value: []byte("one")}, Timeout: 50 * time.Millisecond}, admitted)
				if len(tc.voters) > 1 && driver.node != nil {
					replicationErr = acknowledgeStorageProposal(node)
					driver.checkFailure()
				}
				driver.apply(ctx)
				driver.checkExecutions(ctx)
			}()
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("未进入预期刷盘阶段")
			}
			blockedAt := time.Now()
			require.ErrorIs(t, request.Wait(), vivid.ErrorFutureTimeout)
			snapshot := collector.Snapshot()
			require.EqualValues(t, 1, snapshot.GaugeOrZero(metrics.CoordinationStorageInProgressGauge))
			duration, exists := snapshot.Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
			require.True(t, exists)
			require.EqualValues(t, tc.blockAt-1, duration.Count, "未结束调用不能提前记入耗时样本")
			require.Zero(t, snapshot.CounterOrZero(metrics.CoordinationStorageFailedTotalCounter), "等待超时不等于存储已返回错误")
			require.Len(t, observer.ReadEvents(observability.Query{}).Events, int(tc.blockAt-1), "刷盘完成前不能发布成功事件")
			blockedFor := time.Since(blockedAt)
			release.Do(func() { close(gate.resume) })
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("释放后持久化未完成")
			}
			if len(tc.voters) > 1 && tc.blockAt == 2 && tc.failure != nil {
				require.ErrorIs(t, replicationErr, tc.failure)
			} else {
				require.NoError(t, replicationErr)
			}
			require.Len(t, ctx.replies, 1)
			reply := ctx.replies[0]
			require.ErrorIs(t, reply.Err, ErrRaftOutcomeUnknown)
			require.Equal(t, Result{}, reply.Result)
			_, applied := store.Get("owner")
			if tc.failure == nil {
				require.ErrorIs(t, reply.Err, ErrRaftExecutionTimeout)
				require.True(t, applied, "超时不撤销已提交的认领")
			} else {
				require.ErrorIs(t, reply.Err, tc.failure)
				require.False(t, applied, "刷盘失败不能发布成功或应用未确认的更新")
			}
			require.ErrorIs(t, request.Wait(), vivid.ErrorFutureTimeout, "迟到回执不能覆盖调用方结果")
			snapshot = collector.Snapshot()
			require.Zero(t, snapshot.GaugeOrZero(metrics.CoordinationStorageInProgressGauge))
			duration, _ = snapshot.Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
			require.EqualValues(t, gate.count.Load(), duration.Count)
			events := observer.ReadEvents(observability.Query{}).Events
			require.Len(t, events, int(gate.count.Load()))
			lastEvent := events[len(events)-1]
			require.Equal(t, observability.PhasePersist, lastEvent.Phase)
			if tc.failure != nil {
				require.Equal(t, observability.OutcomeError, lastEvent.Outcome)
			} else {
				require.Equal(t, observability.OutcomeOK, lastEvent.Outcome)
			}
			require.GreaterOrEqual(t, duration.Max, blockedFor.Seconds())
			if tc.failure != nil {
				require.EqualValues(t, 1, snapshot.CounterOrZero(metrics.CoordinationStorageFailedTotalCounter))
			}
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, config)
			require.NoError(t, err)
			defer recovered.Close()
			last, err := recovered.LastIndex()
			require.NoError(t, err)
			require.EqualValues(t, 2, last, "未知结果不重发，失败的完整批次也可能在恢复后存在")
			hard, err := recovered.State()
			require.NoError(t, err)
			if len(tc.voters) > 1 && tc.blockAt == 1 && tc.failure != nil {
				require.EqualValues(t, 1, hard.Commit)
			} else {
				require.EqualValues(t, 2, hard.Commit)
			}
		})
	}
}

func TestRaftStorageMetrics_SnapshotOperations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshots.wal")
	disk := installFixture(t, path)
	defer disk.Close()
	collector := metrics.NewDefaultMetrics()
	storage := newRaftStorageMetrics(disk, collector)
	require.NoError(t, storage.InstallSnapshot(remoteSnapshot(3, 2)))
	require.ErrorIs(t, storage.Compact(remoteSnapshot(3, 2).Data), ErrInvalidRaftUpdate)
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 4, Vote: 2, Commit: 4}}))
	require.NoError(t, storage.Compact(remoteSnapshot(4, 3).Data))
	base, term, err := storage.LogBase()
	require.NoError(t, err)
	require.EqualValues(t, 4, base)
	require.EqualValues(t, 3, term)
	snapshot := collector.Snapshot()
	require.Zero(t, snapshot.GaugeOrZero(metrics.CoordinationStorageInProgressGauge))
	require.EqualValues(t, 1, snapshot.CounterOrZero(metrics.CoordinationStorageFailedTotalCounter))
	duration, ok := snapshot.Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
	require.True(t, ok)
	require.EqualValues(t, 4, duration.Count)
	require.NoError(t, disk.Close())
	recovered, err := OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	defer recovered.Close()
	actual, err := recovered.Snapshot()
	require.NoError(t, err)
	require.Equal(t, remoteSnapshot(4, 3), actual)
}
