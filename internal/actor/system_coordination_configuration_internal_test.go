package actor

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/stretchr/testify/require"
)

func TestSystem_CoordinationConfigurationPublicLifecycle(t *testing.T) {
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), admissionSystemAddress(t))
	s := coordinationTestSystem(t, o)
	_, err := s.CoordinationConfiguration().Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	_, err = s.ChangeCoordinationConfiguration(vivid.CoordinationConfigurationChange{}).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, s.Start())
	waitCoordinationLeader(t, s)
	configuration, err := s.CoordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, o.GroupID, configuration.ClusterName)
	require.EqualValues(t, 1, configuration.NodeID)
	require.Equal(t, vivid.CoordinationMembers{Version: 1, Voters: []uint64{1}}, configuration.Stable)
	require.Nil(t, configuration.Pending)
	_, err = s.ChangeCoordinationConfiguration(vivid.CoordinationConfigurationChange{ExpectedVersion: 1, Voters: []uint64{1, 1}}).Result()
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	_, err = s.ChangeCoordinationConfiguration(vivid.CoordinationConfigurationChange{ExpectedVersion: 2, Voters: []uint64{1}, Learners: []uint64{2}}).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationConflict)
	_, err = s.ChangeCoordinationConfiguration(vivid.CoordinationConfigurationChange{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}}).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationMemberNotRegistered)
	require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	require.NoError(t, s.Stop(3*time.Second))
	_, err = s.CoordinationConfiguration().Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
	_, err = s.ChangeCoordinationConfiguration(vivid.CoordinationConfigurationChange{}).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
	plain := NewSystem()
	require.NoError(t, plain.Start())
	defer plain.Stop(time.Second)
	_, err = plain.CoordinationConfiguration().Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
	_, err = plain.ChangeCoordinationConfiguration(vivid.CoordinationConfigurationChange{}).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
}

func TestSystem_CoordinationConfigurationPublicChangeAndRecovery(t *testing.T) {
	members := map[uint64]string{1: admissionSystemAddress(t), 2: admissionSystemAddress(t), 3: admissionSystemAddress(t)}
	systems := make(map[uint64]*System)
	options := make(map[uint64]coordinationTestConfig)
	for id := uint64(1); id <= 3; id++ {
		o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), members[id])
		o.Members, o.Learners, o.NodeID = members, []uint64{3}, id
		// 多副本经过真实 TCP 与 WAL；竞选窗口须容纳竞争检查下的调度和落盘抖动。
		o.ElectionMin, o.ElectionMax = time.Second, 2*time.Second
		options[id] = o
		systems[id] = coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
		require.NoError(t, systems[id].Start())
	}
	var leader uint64
	require.Eventually(t, func() bool {
		for id := uint64(1); id <= 2; id++ {
			status, err := systems[id].CoordinationStatus(time.Second).Result()
			if err == nil && status.Role == vivid.CoordinationLeader {
				leader = id
				return true
			}
		}
		return false
	}, 8*time.Second, 5*time.Millisecond)
	learner, err := systems[3].CoordinationStatus(time.Second).Result()
	require.NoError(t, err)
	require.True(t, learner.Learner)
	change := vivid.CoordinationConfigurationChange{ExpectedVersion: 1, Voters: []uint64{3}, Learners: []uint64{1, 2}, Timeout: 2 * time.Second}
	_, err = systems[3].ChangeCoordinationConfiguration(change).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotLeader)
	require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	var result vivid.CoordinationConfigurationResult
	// 同步轮询，避免 Eventually 到期后仍有在途提案与测试清理并行。
	// 只重试明确未提案的拒绝；换届后重新观察当前旧 voter，未知结果必须直接报告。
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		leader = 0
		var statusErr error
		for id := uint64(1); id <= 2; id++ {
			var status vivid.CoordinationStatus
			status, statusErr = systems[id].CoordinationStatus(time.Second).Result()
			if statusErr != nil {
				break
			}
			if status.Role == vivid.CoordinationLeader {
				leader = id
				break
			}
		}
		if statusErr != nil {
			err = statusErr
			break
		}
		if leader == 0 {
			err = vivid.ErrorCoordinationNotLeader
			time.Sleep(5 * time.Millisecond)
			continue
		}
		result, err = systems[leader].ChangeCoordinationConfiguration(change).Result()
		var proposed *vivid.CoordinationChangeError
		if err == nil || errors.As(err, &proposed) || errors.Is(err, vivid.ErrorCoordinationOutcomeUnknown) || errors.Is(err, clusterstore.ErrRaftRuntimeClosed) {
			break
		}
		if !errors.Is(err, vivid.ErrorCoordinationLearnerNotReady) && !errors.Is(err, vivid.ErrorCoordinationNotLeader) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Version)
	require.Positive(t, result.Index)
	waitLeader := func(system *System) {
		require.Eventually(t, func() bool {
			status, err := system.CoordinationStatus(time.Second).Result()
			return err == nil && status.Role == vivid.CoordinationLeader
		}, 8*time.Second, 5*time.Millisecond)
	}
	waitLeader(systems[3])
	require.Eventually(t, func() bool {
		status, err := systems[3].CoordinationStatus(time.Second).Result()
		return err == nil && status.ConfigurationVersion == 2 && !status.Joint
	}, 3*time.Second, 5*time.Millisecond)
	configuration, err := systems[3].CoordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, vivid.CoordinationMembers{Version: 2, Voters: []uint64{3}, Learners: []uint64{1, 2}}, configuration.Stable)
	require.Nil(t, configuration.Pending)
	configuration.Stable.Voters[0] = 99
	configuration.Stable.Learners[0] = 99
	configuration, err = systems[3].CoordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, []uint64{3}, configuration.Stable.Voters)
	require.Equal(t, []uint64{1, 2}, configuration.Stable.Learners)
	status, err := systems[leader].CoordinationStatus(time.Second).Result()
	require.NoError(t, err)
	require.True(t, status.Learner)
	require.False(t, status.Joint)
	// 虚拟协调客户端沿用初始角色计算 token，但须联络初始 Learner 中的新 Leader。
	client, err := newRaftControlClient(systems[leader], coordinationInitialConfig(systems[leader].options.ClusterOptions, leader), map[uint64]vivid.ActorRef{
		1: systems[1].coordinationRef, 2: systems[2].coordinationRef, 3: systems[3].coordinationRef,
	})
	require.NoError(t, err)
	reply, err := client.call(context.Background(), clusterstore.RaftControlExecute, clusterstore.Command{Operation: clusterstore.Put, Key: "public", Value: []byte("owner")}, "")
	require.NoError(t, err)
	require.NoError(t, reply.Err())
	require.True(t, reply.Execution().Result.Applied)
	business := publicVirtualSystem(t, admissionSystemAddress(t),
		testVirtualRoutingOption(virtualClusterTestOptions{GroupID: options[1].GroupID, Members: members}),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterCoordinationLearners(3), vivid.WithActorSystemClusterBootstrap(true)))
	ownership, err := business.LookupVirtualActorOwnership("worker", "not-created", 2*time.Second).Result()
	require.NoError(t, err, "公共虚拟客户端须使用与托管节点相同的初始角色身份，并能联络晋升的 Leader")
	require.False(t, ownership.Exists)
	require.NoError(t, systems[3].Stop(3*time.Second))
	o := options[3]
	o.Create = false
	recovered := coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, recovered.Start())
	waitLeader(recovered)
	configuration, err = recovered.CoordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.EqualValues(t, 2, configuration.Stable.Version)
	require.Equal(t, []uint64{3}, configuration.Stable.Voters, "原始 Learner 声明不能覆盖恢复后的晋升角色")
}

func TestSystem_CoordinationConfigurationChangeOwnBudget(t *testing.T) {
	gate := newOperationMetricsGate(t)
	members := map[uint64]string{1: admissionSystemAddress(t), 2: admissionSystemAddress(t), 3: admissionSystemAddress(t)}
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), members[1])
	o.Members, o.Learners = members, []uint64{2, 3}
	s := coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)),
		vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(gate), vivid.WithActorSystemDefaultAskTimeout(time.Nanosecond))
	require.NoError(t, s.Start())
	waitCoordinationLeader(t, s)
	// 清理顺序先释放指标入口，再等待系统关闭；此处不冒充真实 Sync 阻塞。
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	gate.armed.Store(true)
	change := vivid.CoordinationConfigurationChange{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}, Timeout: time.Second}
	pending := s.ChangeCoordinationConfiguration(change)
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("管理请求未进入存储执行")
	}
	change.Voters[0], change.Learners[0] = 99, 99
	configuration, err := s.CoordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, configuration.Stable.Version)
	require.Nil(t, configuration.Pending, "准备中的配置不能提前成为查询结果")
	marker := future.NewFuture[vivid.Message](nil, 20*time.Millisecond, nil)
	require.ErrorIs(t, marker.Wait(), vivid.ErrorFutureTimeout)
	close(gate.resume)
	result, err := pending.Result()
	require.NoError(t, err, "管理请求不得套用默认的1ns Ask超时")
	require.EqualValues(t, 2, result.Version)
	configuration, err = s.CoordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, []uint64{1}, configuration.Stable.Voters)
	require.Equal(t, []uint64{2}, configuration.Stable.Learners, "公共入口在返回前冻结请求切片")
}
