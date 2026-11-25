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

func finishConfigurationOperations(t *testing.T, driver *RaftActor, ctx *operationTestContext) {
	t.Helper()
	for count := 0; driver.operations.active != nil; count++ {
		require.Less(t, count, 20)
		receiveOperation(t, driver, ctx)
	}
}

func configurationResult(t *testing.T, ctx *operationTestContext) RaftRuntimeConfigurationResult {
	t.Helper()
	for count := 0; count < 100; count++ {
		message := operationReply(t, ctx)
		if result, ok := message.(RaftRuntimeConfigurationResult); ok {
			return result
		}
	}
	t.Fatal("未收到成员变更结果")
	return RaftRuntimeConfigurationResult{}
}

func TestRaftConfigurationOperation_AutomaticCompletion(t *testing.T) {
	driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
	ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	require.Nil(t, driver.node.configuration)
	require.EqualValues(t, 1, driver.applied)
	require.True(t, driver.runtimeStatus().PendingConfiguration)
	require.Empty(t, ctx.system.box.replies)
	ctx.message = RaftRuntimeLocalGet{Key: "owner"}
	driver.OnReceive(ctx)
	local := operationReply(t, ctx).(RaftRuntimeRecord)
	require.NoError(t, local.Err)
	require.EqualValues(t, 1, local.Index, "配置刷盘期间本地诊断仍可读取已应用前缀")
	close(gate.resume)
	waitStorageSave(t, driver.operations.active.done)
	require.Nil(t, driver.node.configuration, "刷盘返回不能提前发布配置或成功结果")
	finishConfigurationOperations(t, driver, ctx)
	result := configurationResult(t, ctx)
	require.NoError(t, result.Err)
	require.EqualValues(t, 2, result.Version)
	require.EqualValues(t, 2, result.Index)
	require.EqualValues(t, 1, result.Term)
	require.EqualValues(t, 3, driver.applied)
	require.EqualValues(t, 2, gate.count.Load(), "新旧两组均为本地一票时，每个阶段只需一次真实 Sync")
	require.Nil(t, driver.configurationWait)
	require.False(t, driver.runtimeStatus().PendingConfiguration)
	require.Empty(t, driver.node.quorum().outgoing)
	require.Equal(t, []uint64{2}, driver.node.configuration.stable.Learners)
}

func TestRaftConfigurationOperation_Admission(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*RaftActor, *operationTestContext, *RaftRuntimeChangeConfiguration)
		want error
	}{
		{name: "version", edit: func(_ *RaftActor, _ *operationTestContext, m *RaftRuntimeChangeConfiguration) { m.ExpectedVersion = 2 }, want: ErrRaftConfigurationConflict},
		{name: "zero version", edit: func(_ *RaftActor, _ *operationTestContext, m *RaftRuntimeChangeConfiguration) { m.ExpectedVersion = 0 }, want: ErrInvalidRaftConfigurationRequest},
		{name: "timeout", edit: func(_ *RaftActor, _ *operationTestContext, m *RaftRuntimeChangeConfiguration) { m.Timeout = -1 }, want: ErrInvalidRaftConfigurationRequest},
		{name: "sender", edit: func(_ *RaftActor, c *operationTestContext, _ *RaftRuntimeChangeConfiguration) { c.sender = nil }, want: ErrInvalidRaftConfigurationRequest},
		{name: "follower", edit: func(a *RaftActor, _ *operationTestContext, _ *RaftRuntimeChangeConfiguration) { a.node.follow(0) }, want: ErrRaftNotLeader},
		{name: "unknown", edit: func(_ *RaftActor, _ *operationTestContext, m *RaftRuntimeChangeConfiguration) {
			m.Learners = []uint64{99}
		}, want: ErrRaftConfigurationUnsupported},
		{name: "not caught up", edit: func(a *RaftActor, _ *operationTestContext, m *RaftRuntimeChangeConfiguration) {
			m.Voters = []uint64{1, 2}
			m.Learners = nil
			a.node.peers[2].match = 0
		}, want: ErrRaftLearnerNotReady},
		{name: "duplicate", edit: func(_ *RaftActor, _ *operationTestContext, m *RaftRuntimeChangeConfiguration) {
			m.Voters = []uint64{1, 1}
		}, want: ErrInvalidRaftConfigurationChange},
		{name: "size", edit: func(_ *RaftActor, _ *operationTestContext, m *RaftRuntimeChangeConfiguration) {
			m.Learners = make([]uint64, maxRaftMembers)
		}, want: ErrInvalidRaftConfigurationRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver, ctx, _ := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
			message := RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
			tc.edit(driver, ctx, &message)
			ctx.message = message
			driver.OnReceive(ctx)
			if ctx.sender != nil {
				result := configurationResult(t, ctx)
				require.ErrorIs(t, result.Err, tc.want)
				require.NotErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
				require.Zero(t, result.Index)
			} else {
				require.Empty(t, ctx.system.box.replies)
			}
			require.Nil(t, driver.configurationWait)
			require.Nil(t, driver.node.configuration)
			last, err := driver.storage.LastIndex()
			require.NoError(t, err)
			require.EqualValues(t, 1, last)
		})
	}
}

func TestRaftConfigurationOperation_QueuedOwnershipAndVersion(t *testing.T) {
	driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
	ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "owner"}}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	message := RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
	ctx.message = message
	driver.OnReceive(ctx)
	message.Voters[0], message.Learners[0] = 99, 99
	ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{3}}
	driver.OnReceive(ctx)
	close(gate.resume)
	finishConfigurationOperations(t, driver, ctx)
	require.NoError(t, configurationResult(t, ctx).Err)
	rejected := configurationResult(t, ctx)
	require.ErrorIs(t, rejected.Err, ErrRaftConfigurationConflict)
	require.NotErrorIs(t, rejected.Err, ErrRaftOutcomeUnknown)
	require.Equal(t, []uint64{2}, driver.node.configuration.stable.Learners)
	require.EqualValues(t, 2, driver.node.configurationVersion())
}

func TestRaftConfigurationOperation_TimeoutDoesNotCancel(t *testing.T) {
	driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
	ctx.scheduler = new(electionTestScheduler)
	ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	driver.configurationWait.deadline = time.Now().Add(-time.Second)
	ctx.message = raftActorTick{lifetime: driver.lifetime}
	driver.OnReceive(ctx)
	result := configurationResult(t, ctx)
	require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
	require.ErrorIs(t, result.Err, ErrRaftConfigurationTimeout)
	require.Positive(t, result.Index)
	require.Nil(t, driver.configurationWait)
	close(gate.resume)
	finishConfigurationOperations(t, driver, ctx)
	require.EqualValues(t, 2, driver.node.configurationVersion())
	require.Empty(t, driver.node.quorum().outgoing, "原等待者结束不取消自动完成")
	for len(ctx.system.box.replies) > 0 {
		_, duplicate := operationReply(t, ctx).(RaftRuntimeConfigurationResult)
		require.False(t, duplicate)
	}
}

func TestRaftConfigurationOperation_PersistenceFailure(t *testing.T) {
	for _, stage := range []int32{1, 2} {
		t.Run(string(rune('0'+stage)), func(t *testing.T) {
			driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
			gate.blockAt, gate.failure = stage, io.ErrUnexpectedEOF
			ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
			driver.OnReceive(ctx)
			if stage == 2 {
				receiveOperation(t, driver, ctx)
			}
			waitStorageSave(t, gate.entered)
			close(gate.resume)
			finishConfigurationOperations(t, driver, ctx)
			result := configurationResult(t, ctx)
			require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
			require.ErrorIs(t, result.Err, io.ErrUnexpectedEOF)
			require.Nil(t, driver.node)
			require.Nil(t, driver.configurationWait)
		})
	}
}

func TestRaftConfigurationOperation_AbnormalPersistenceRepliesOnce(t *testing.T) {
	for _, mode := range []string{"panic", "goexit"} {
		t.Run(mode, func(t *testing.T) {
			driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
			driver.storage.journal.file = interruptedSaveFile{journalFile: gate.journalFile, mode: mode}
			ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
			driver.OnReceive(ctx)
			finishConfigurationOperations(t, driver, ctx)
			result := configurationResult(t, ctx)
			require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
			require.Positive(t, result.Index)
			require.Nil(t, driver.configurationWait)
			require.Nil(t, driver.node)
			require.Empty(t, ctx.system.box.replies, "异常退出也只能结束一次管理请求")
		})
	}
}

func TestRaftConfigurationOperation_ExpiredAbnormalCompletionDoesNotReplyAgain(t *testing.T) {
	for _, mode := range []string{"panic", "goexit"} {
		t.Run(mode, func(t *testing.T) {
			driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
			driver.storage.journal.file = interruptedSaveFile{journalFile: gate.journalFile, mode: mode}
			ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
			driver.OnReceive(ctx)
			waitStorageSave(t, driver.operations.active.done)
			// 异常结果已产生但尚未交接；超时先消费等待，随后错误交接不能再次回复。
			driver.configurationWait.deadline = time.Now().Add(-time.Second)
			driver.checkConfigurationWait(ctx)
			result := configurationResult(t, ctx)
			require.ErrorIs(t, result.Err, ErrRaftConfigurationTimeout)
			finishConfigurationOperations(t, driver, ctx)
			require.Empty(t, ctx.system.box.replies)
			require.Nil(t, driver.configurationWait)
		})
	}
}

func TestRaftConfigurationOperation_NewVotersNeedJointMajorities(t *testing.T) {
	driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
	close(gate.resume)
	driver.node.peers[2].match = 1 // 本任 Leader 已确认旧尾部；新联合条目尚无远端确认。
	ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1, 2}, Learners: []uint64{3}}
	driver.OnReceive(ctx)
	finishConfigurationOperations(t, driver, ctx)
	require.EqualValues(t, 1, driver.node.hard.Commit, "旧组单票不能原子提交新双票多数派")
	require.EqualValues(t, 2, driver.node.configuration.jointIndex)
	require.Zero(t, driver.node.configuration.finalIndex, "联合记录未提交不得自动追加完成")
	require.NotNil(t, driver.configurationWait)
	ctx.message = new(vivid.OnKill)
	driver.OnReceive(ctx)
	result := configurationResult(t, ctx)
	require.ErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
	require.ErrorIs(t, result.Err, ErrRaftRuntimeClosed)
}

func TestRaftConfigurationOperation_QueuedExpiration(t *testing.T) {
	driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
	ctx.message = RaftRuntimeExecute{Command: Command{Operation: Put, Key: "owner"}}
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}, Timeout: time.Millisecond}
	driver.OnReceive(ctx)
	driver.operations.queue[driver.operations.head].admitted = time.Now().Add(-time.Second)
	close(gate.resume)
	finishConfigurationOperations(t, driver, ctx)
	result := configurationResult(t, ctx)
	require.ErrorIs(t, result.Err, ErrRaftConfigurationTimeout)
	require.NotErrorIs(t, result.Err, ErrRaftOutcomeUnknown)
	require.Zero(t, result.Index)
	require.Nil(t, driver.node.configuration)
	require.Nil(t, driver.configurationWait)
}

func TestRaftConfigurationOperation_QueryAndPendingResult(t *testing.T) {
	driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
	gate.blockAt = 2
	ctx.message = RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}
	driver.OnReceive(ctx)
	receiveOperation(t, driver, ctx)
	waitStorageSave(t, gate.entered)
	ctx.message = RaftRuntimeConfigurationRequest{}
	driver.OnReceive(ctx)
	// 先释放联合记录的模拟出站包，定位配置查询回复。
	var configuration RaftRuntimeConfiguration
	for range 10 {
		if result, ok := operationReply(t, ctx).(RaftRuntimeConfiguration); ok {
			configuration = result
			break
		}
	}
	require.NoError(t, configuration.Err)
	require.EqualValues(t, 1, configuration.Stable.Version)
	require.EqualValues(t, 2, configuration.Applied)
	require.EqualValues(t, 2, configuration.Pending.Version)
	configuration.Stable.Voters[0] = 99
	configuration.Pending.Learners[0] = 99
	require.Equal(t, []uint64{1}, driver.node.configuration.stable.Voters)
	require.Equal(t, []uint64{2}, driver.node.configuration.pending.Learners)
	require.NotNil(t, driver.configurationWait)
	close(gate.resume)
	finishConfigurationOperations(t, driver, ctx)
	require.NoError(t, configurationResult(t, ctx).Err)
	ctx.message = RaftRuntimeConfigurationRequest{}
	driver.OnReceive(ctx)
	stable := operationReply(t, ctx).(RaftRuntimeConfiguration)
	require.NoError(t, stable.Err)
	require.EqualValues(t, 2, stable.Stable.Version)
	require.Nil(t, stable.Pending)
	require.Equal(t, []uint64{2}, stable.Stable.Learners)
	require.EqualValues(t, 3, stable.Applied)
}

func TestRaftConfigurationOperation_RecoveryWithoutWaiter(t *testing.T) {
	for _, final := range []bool{false, true} {
		for _, compact := range []bool{false, true} {
			t.Run(fmt.Sprintf("final=%t/compact=%t", final, compact), func(t *testing.T) {
				config := RaftConfig{GroupID: "configuration-recovery", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2, 3}}
				path := filepath.Join(t.TempDir(), "configuration.wal")
				storage, err := CreateRaftStorage(path, config)
				require.NoError(t, err)
				data, err := encodeRaftConfigurationChange(storage.config, []uint64{1}, []uint64{2})
				require.NoError(t, err)
				entries := []RaftEntry{{Index: 1, Term: 1}, {Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: data}}
				if final {
					entries = append(entries, RaftEntry{Index: 3, Term: 1, Type: RaftEntryConfigurationFinal, Data: data})
				}
				require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 2}, Entries: entries}))
				if compact {
					store := Store{index: 2}
					require.NoError(t, storage.Compact(store.Snapshot()))
				}
				require.NoError(t, storage.Close())
				driver, ctx := startConfigurationDriver(t, path, config)
				require.NoError(t, driver.err)
				require.Nil(t, driver.configurationWait)
				driver.electionDeadline = time.Time{}
				ctx.message = raftActorTick{lifetime: driver.lifetime}
				driver.OnReceive(ctx)
				finishConfigurationOperations(t, driver, ctx)
				require.NoError(t, driver.err)
				require.EqualValues(t, 2, driver.node.configurationVersion())
				require.EqualValues(t, 4, driver.applied)
				require.Empty(t, driver.node.quorum().outgoing)
				base, _, err := driver.storage.LogBase()
				require.NoError(t, err)
				count := 0
				for index := base + 1; index <= driver.applied; index++ {
					entry, err := driver.storage.Entry(index)
					require.NoError(t, err)
					if entry.Type == RaftEntryConfigurationFinal {
						count++
					}
				}
				require.Equal(t, 1, count, "已有未提交完成记录须继续复制，不能重复追加")
			})
		}
	}
}
