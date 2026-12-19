package clusterstore

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestShardObservation_StatisticsCategoriesAndConcurrentPublication(t *testing.T) {
	a := new(RaftActor)
	outcomes := []error{nil, ErrRaftNotLeader, ErrRaftReadCapacity, ErrRaftReadTimeout, ErrRaftOutcomeUnknown, ErrInvalidRaftRead, ErrRaftRuntimeClosed}
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for _, err := range outcomes {
				a.observeRequest(false, RaftControlGet, err, false, time.Now().Add(-time.Millisecond))
				a.requestStatistics.mu.Lock()
				copy := a.requestStatistics.values.Read
				a.requestStatistics.mu.Unlock()
				if copy.Completed != copy.Succeeded+copy.Conflict+copy.NotLeader+copy.Capacity+copy.Timeout+copy.Unknown+copy.Invalid+copy.Unavailable {
					t.Error("分类与完成数必须在同一观察点发布")
				}
			}
		}()
	}
	workers.Wait()
	read := a.requestStatistics.values.Read
	require.EqualValues(t, 56, read.Completed)
	for _, count := range []uint64{read.Succeeded, read.NotLeader, read.Capacity, read.Timeout, read.Unknown, read.Invalid, read.Unavailable} {
		require.EqualValues(t, 8, count)
	}
	require.Positive(t, read.Duration)
	require.Positive(t, read.MaxDuration)
	a.observeRequest(true, 0, nil, true)
	a.observeRequest(false, RaftControlValidate, nil, true)
	require.EqualValues(t, 1, a.requestStatistics.values.Write.Conflict)
	require.EqualValues(t, 1, a.requestStatistics.values.Validate.Conflict)
	a.observeRequest(true, 0, errors.Join(ErrRaftOutcomeUnknown, ErrRaftExecutionTimeout), false)
	require.EqualValues(t, 1, a.requestStatistics.values.Write.Unknown, "未知优先于普通超时，不能暗示未提交")
}

func TestShardObservation_PersistenceBoundaryQueueRejectionAndCopies(t *testing.T) {
	driver, ctx, gate, _ := newOperationDriver(t)
	key, err := BusinessKey("rooms", "one")
	require.NoError(t, err)
	ctx.message = RaftRuntimeExecute{Command: Command{Operation: BusinessPut, Key: key, Value: []byte("value")}}
	driver.OnReceive(ctx)
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("没有进入真实持久化")
	}
	ctx.message = RaftObservationRequest{}
	driver.OnReceive(ctx)
	require.Empty(t, ctx.system.box.replies, "观察不能读取后台正在写入的状态")
	// 不等待后台刷盘也能明确拒绝超额请求，拒绝统计须与后台完成统计安全合并。
	for range maxRaftOperations - 2 {
		ctx.message = RaftRuntimeGet{Key: key, Timeout: time.Minute}
		driver.OnReceive(ctx)
	}
	ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "overload"}}
	driver.OnReceive(ctx)
	rejected := operationReply(t, ctx).(RaftRuntimeExecution)
	require.ErrorIs(t, rejected.Err, ErrRaftExecutionCapacity)
	ctx.message = RaftObservationRequest{}
	driver.OnReceive(ctx)
	require.ErrorIs(t, operationReply(t, ctx).(error), ErrRaftOperationCapacity, "拒绝采样不能返回看似完整的零值快照")
	// 此处验证等待阶段计时，显式保持阻塞以跨过 Windows 时钟分辨率。
	time.Sleep(20 * time.Millisecond)
	close(gate.resume)
	receiveOperation(t, driver, ctx)
	written := operationReply(t, ctx).(RaftRuntimeExecution)
	require.NoError(t, written.Err)
	require.True(t, written.Result.Applied)
	observed := operationReply(t, ctx).(ShardObservation)
	require.Equal(t, len(key)+5, observed.Capacity.SharedBytes)
	require.Equal(t, 1, observed.Capacity.SharedEntries)
	require.Equal(t, driver.applied, observed.Status.Applied)
	require.EqualValues(t, 2, observed.Requests.Write.Completed)
	require.EqualValues(t, 1, observed.Requests.Write.Succeeded)
	require.EqualValues(t, 1, observed.Requests.Write.Capacity)
	require.Positive(t, observed.Requests.Write.Duration)
	require.NotEmpty(t, observed.Group)
	require.Len(t, observed.Replicas, 1)
	observed.Replicas[0].ID = 99
	observed.Configuration.Stable.Voters[0] = 99
	// 后续排队只读会产生回执；先处理完后台通知，再取得下一完整采样。
	for driver.operations.active != nil || driver.operations.count != 0 {
		receiveOperation(t, driver, ctx)
	}
	for len(ctx.system.box.replies) > 0 {
		<-ctx.system.box.replies
	}
	ctx.message = RaftObservationRequest{}
	driver.OnReceive(ctx)
	fresh := operationReply(t, ctx).(ShardObservation)
	require.EqualValues(t, 1, fresh.Replicas[0].ID)
	require.EqualValues(t, 1, fresh.Configuration.Stable.Voters[0])
	require.Equal(t, observed.Requests.Write, fresh.Requests.Write, "观察本身不计入业务完成数")
}
