package actor

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestRaftBootstrapSuccessor_TCPAndRestart(t *testing.T) {
	address, successorAddress, targetAddress := admissionSystemAddress(t), admissionSystemAddress(t), admissionSystemAddress(t)
	options := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), address)
	// 保持接班节点先竞选的顺序，同时为真实 WAL 与指针检查预留无故障调度余量。
	options.ElectionMin, options.ElectionMax = 2*time.Second, 3*time.Second
	source := coordinationTestSystem(t, options)
	require.NoError(t, source.Start())
	require.Eventually(t, func() bool {
		status, err := source.CoordinationStatus(time.Second).Result()
		return err == nil && status.Role == vivid.CoordinationLeader
	}, 6*time.Second, 5*time.Millisecond)
	var revision uint64
	require.Eventually(t, func() bool {
		status, err := source.CoordinationStatus(time.Second).Result()
		if err == nil {
			revision = status.RegistrationRevision
		}
		return revision != 0
	}, 3*time.Second, 5*time.Millisecond)
	execute := func(system *System, ref vivid.ActorRef, command clusterstore.Command) clusterstore.RaftRuntimeExecution {
		result, err := system.Ask(ref, clusterstore.RaftRuntimeExecute{Command: command}, 3*time.Second).Result()
		require.NoError(t, err)
		value := result.(clusterstore.RaftRuntimeExecution)
		require.NoError(t, value.Err)
		require.NoError(t, value.Result.Err)
		require.True(t, value.Result.Applied)
		return value
	}
	prepare := func(system *System, ref vivid.ActorRef, id uint64, address string) clusterstore.RaftRuntimeLearnerPreparation {
		result, err := system.Ask(ref, clusterstore.RaftRuntimePrepareLearner{ID: id, Address: address}, 6*time.Second).Result()
		require.NoError(t, err)
		value := result.(clusterstore.RaftRuntimeLearnerPreparation)
		require.NoError(t, value.Err)
		require.Equal(t, clusterstore.RaftLearnerReserved, value.Phase)
		return value
	}
	initial := coordinationInitialConfig(source.options.ClusterOptions, 1)
	prepared := prepare(source, source.coordinationRef, 4, successorAddress)
	handoff := func(system *System, ref vivid.ActorRef, id uint64) clusterstore.RaftRuntimeBootstrap {
		result, err := system.Ask(ref, clusterstore.RaftRuntimeBootstrapRequest{ID: id}, time.Second).Result()
		require.NoError(t, err)
		value := result.(clusterstore.RaftRuntimeBootstrap)
		require.NoError(t, value.Err)
		return value
	}
	start := func(address, path string, config clusterstore.RaftConfig, create bool) (*System, vivid.ActorRef) {
		system := publicVirtualSystem(t, address)
		routes := make(map[uint64]vivid.ActorRef)
		for _, member := range config.Registration {
			ref, err := NewRef(member.Address, "/@coordination")
			require.NoError(t, err)
			routes[member.ID] = ref
		}
		self, err := NewRef(address, "/@coordination")
		require.NoError(t, err)
		routes[config.NodeID] = self
		driver, err := clusterstore.NewRaftActor(clusterstore.RaftActorOptions{Path: path, Config: config, Create: create, Routes: routes, HeartbeatInterval: 5 * time.Millisecond, ElectionMin: 800 * time.Millisecond, ElectionMax: 1200 * time.Millisecond})
		require.NoError(t, err)
		ref, err := system.ActorOf(driver, vivid.WithActorName("@coordination"))
		require.NoError(t, err)
		return system, ref
	}
	status := func(system *System, ref vivid.ActorRef) clusterstore.RaftRuntimeStatus {
		result, err := system.Ask(ref, clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
		require.NoError(t, err)
		value := result.(clusterstore.RaftRuntimeStatus)
		require.NoError(t, value.Err)
		return value
	}
	successorConfig := prepared.Config
	successorPath := filepath.Join(t.TempDir(), "successor.wal")
	successor, successorRef := start(successorAddress, successorPath, successorConfig, true)
	require.Eventually(t, func() bool {
		result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeLearnerConfirmationRequest{ID: 4}, time.Second).Result()
		return err == nil && result.(clusterstore.RaftRuntimeLearnerConfirmation).Confirmed
	}, 5*time.Second, 5*time.Millisecond)
	result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeAdmitLearner{ID: 4, ExpectedVersion: 1}, 3*time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeConfigurationResult).Err)
	require.Eventually(t, func() bool {
		result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeChangeConfiguration{ExpectedVersion: 2, Voters: []uint64{1, 4}}, 3*time.Second).Result()
		return err == nil && result.(clusterstore.RaftRuntimeConfigurationResult).Err == nil
	}, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return status(successor, successorRef).ConfigurationVersion == 3 }, 3*time.Second, 5*time.Millisecond)
	// 转为单voter之前先让4当选，避免旧Leader移除自身后尚未传播完成通知。
	group, err := clusterstore.RaftControlGroup(initial)
	require.NoError(t, err)
	packet := clusterstore.RaftMessage{Cluster: group, Type: clusterstore.RaftVoteRequest, From: 4, To: 1, Term: status(successor, successorRef).Term + 1, Index: status(successor, successorRef).LastIndex, LogTerm: status(successor, successorRef).Term}
	data, err := clusterstore.EncodeRaftPacket(packet)
	require.NoError(t, err)
	successor.TellWithSender(successorRef, source.coordinationRef, &clusterstore.RaftWire{Data: data})
	// 旧Leader收到高任期请求后退位，由实际周期竞选重新选主；测试不伪造成功选票。
	require.Eventually(t, func() bool { return status(successor, successorRef).Role == clusterstore.RaftLeader }, 5*time.Second, 5*time.Millisecond)
	result, err = successor.Ask(successorRef, clusterstore.RaftRuntimeChangeConfiguration{ExpectedVersion: 3, Voters: []uint64{4}}, 3*time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeConfigurationResult).Err)
	require.NoError(t, source.Stop(3*time.Second))
	prepared = prepare(successor, successorRef, 5, targetAddress)
	execute(successor, successorRef, clusterstore.Command{Operation: clusterstore.Put, Key: "large", Value: bytes.Repeat([]byte("v"), 1<<20)})
	config := prepared.Config
	path := filepath.Join(t.TempDir(), "target.wal")
	target, targetRef := start(targetAddress, path, config, true)
	require.Eventually(t, func() bool {
		current := status(target, targetRef)
		return current.RegistrationRevision == prepared.RegistrationRevision && current.BaseIndex >= prepared.RegistrationRevision
	}, 8*time.Second, 5*time.Millisecond, "新Leader须自行准备并发送引导快照")
	require.True(t, status(target, targetRef).Bootstrapping)
	require.NoError(t, target.Stop(3*time.Second))
	require.NoError(t, successor.Stop(3*time.Second))
	successor, successorRef = start(successorAddress, successorPath, successorConfig, false)
	require.Eventually(t, func() bool { return status(successor, successorRef).Role == clusterstore.RaftLeader }, 5*time.Second, 5*time.Millisecond)
	target, targetRef = start(targetAddress, path, handoff(successor, successorRef, 5).Config, false)
	execute(successor, successorRef, clusterstore.Command{Operation: clusterstore.Put, Key: "after-restart", Value: []byte("value")})
	require.Eventually(t, func() bool {
		result, err := target.Ask(targetRef, clusterstore.RaftRuntimeLocalGet{Key: "after-restart"}, time.Second).Result()
		return err == nil && result.(clusterstore.RaftRuntimeRecord).Exists
	}, 5*time.Second, 5*time.Millisecond)
	require.True(t, status(target, targetRef).Bootstrapping)
	// 重启后以相同身份继续只读取已有预留，不新增登记或日志。
	again := prepare(successor, successorRef, 5, targetAddress)
	require.Zero(t, again.Index)
	require.Equal(t, prepared.Config, again.Config)
	require.Equal(t, prepared.ReservationRevision, again.ReservationRevision)
}
