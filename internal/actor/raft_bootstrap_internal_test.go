package actor

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestRaftBootstrap_TCPAutomaticReplicationAndRestart(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprint(compact), func(t *testing.T) { runRaftBootstrapTCP(t, compact, false) })
	}
}

func TestLearnerAdmission_TCPAndRestart(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprint(compact), func(t *testing.T) { runRaftBootstrapTCP(t, compact, true) })
	}
}

func runRaftBootstrapTCP(t *testing.T, compact, admit bool) {
	address, target := admissionSystemAddress(t), admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), address)
	source := coordinationTestSystem(t, o)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	var revision uint64
	require.Eventually(t, func() bool {
		status, err := source.CoordinationStatus(time.Second).Result()
		if err == nil {
			revision = status.RegistrationRevision
		}
		return revision != 0
	}, 3*time.Second, 5*time.Millisecond)
	command, err := clusterstore.RegisterMembersCommand(revision, []clusterstore.RegisteredMember{{ID: 1, Address: address}, {ID: 4, Address: target}})
	require.NoError(t, err)
	// 提交包含真实刷盘，外层等待覆盖执行器默认的五秒预算；状态查询仍使用短预算。
	result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeExecute{Command: command}, 6*time.Second).Result()
	require.NoError(t, err)
	executed := result.(clusterstore.RaftRuntimeExecution)
	require.NoError(t, executed.Err)
	require.True(t, executed.Result.Applied)
	result, err = source.Ask(source.coordinationRef, clusterstore.RaftRuntimeLocalLog{}, time.Second).Result()
	require.NoError(t, err)
	log := result.(clusterstore.RaftRuntimeLog)
	require.NoError(t, log.Err)
	var store clusterstore.Store
	for _, entry := range log.Entries {
		decoded, err := clusterstore.DecodeCommand(entry.Data)
		require.NoError(t, err)
		_, err = store.Apply(entry.Index, decoded)
		require.NoError(t, err)
	}
	config, err := store.PrepareRaftBootstrap(coordinationInitialConfig(source.options.ClusterOptions, 1), 4)
	require.NoError(t, err)
	reservation, err := store.PrepareLearnerReservation(coordinationInitialConfig(source.options.ClusterOptions, 1), 4)
	require.NoError(t, err)
	result, err = source.Ask(source.coordinationRef, clusterstore.RaftRuntimeExecute{Command: reservation}, 6*time.Second).Result()
	require.NoError(t, err)
	reserved := result.(clusterstore.RaftRuntimeExecution)
	require.NoError(t, reserved.Err)
	require.True(t, reserved.Result.Applied)
	// 预留后继续追加登记，重新取得的引导身份仍须匹配目标原WAL。
	command, err = clusterstore.RegisterMembersCommand(executed.Index, []clusterstore.RegisteredMember{{ID: 1, Address: address}, {ID: 4, Address: target}, {ID: 5, Address: "127.0.0.1:1"}})
	require.NoError(t, err)
	result, err = source.Ask(source.coordinationRef, clusterstore.RaftRuntimeExecute{Command: command}, 6*time.Second).Result()
	require.NoError(t, err)
	registered := result.(clusterstore.RaftRuntimeExecution)
	require.NoError(t, registered.Err)
	require.True(t, registered.Result.Applied)
	handoff := func() clusterstore.RaftRuntimeBootstrap {
		result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeBootstrapRequest{ID: 4}, time.Second).Result()
		require.NoError(t, err)
		value := result.(clusterstore.RaftRuntimeBootstrap)
		require.NoError(t, value.Err)
		require.Equal(t, config, value.Config)
		require.Equal(t, reserved.Index, value.ReservationRevision)
		require.Equal(t, registered.Index, value.RegistrationRevision)
		return value
	}
	require.False(t, handoff().Admitted)
	if compact {
		for index := range 5 {
			result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: fmt.Sprint(index), Value: bytes.Repeat([]byte("v"), 1<<20)}}, 6*time.Second).Result()
			require.NoError(t, err)
			require.NoError(t, result.(clusterstore.RaftRuntimeExecution).Err)
		}
		result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeCompact{}, 3*time.Second).Result()
		require.NoError(t, err)
		require.NoError(t, result.(clusterstore.RaftRuntimeResult).Err)
	}
	path := filepath.Join(t.TempDir(), "joining.wal")
	start := func(create bool) (*System, vivid.ActorRef) {
		bootstrap := handoff()
		system := publicVirtualSystem(t, target)
		self, err := NewRef(target, "/@coordination")
		require.NoError(t, err)
		driver, err := clusterstore.NewRaftActor(clusterstore.RaftActorOptions{Path: path, Config: bootstrap.Config, Create: create, Routes: map[uint64]vivid.ActorRef{1: source.coordinationRef, 4: self}, HeartbeatInterval: 5 * time.Millisecond, ElectionMin: 30 * time.Millisecond, ElectionMax: 60 * time.Millisecond})
		require.NoError(t, err)
		ref, err := system.ActorOf(driver, vivid.WithActorName("@coordination"))
		require.NoError(t, err)
		return system, ref
	}
	system, ref := start(true)
	status := func() clusterstore.RaftRuntimeStatus {
		result, err := system.Ask(ref, clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
		require.NoError(t, err)
		value := result.(clusterstore.RaftRuntimeStatus)
		require.NoError(t, value.Err)
		return value
	}
	require.True(t, status().Bootstrapping)
	group, err := clusterstore.RaftControlGroup(config)
	require.NoError(t, err)
	// Leader 从已提交登记自行发现目标；不由测试构造或手工发送复制包。
	require.Eventually(t, func() bool { return status().RegistrationRevision == registered.Index }, 3*time.Second, 5*time.Millisecond)
	confirmed := func() clusterstore.RaftRuntimeLearnerConfirmation {
		result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeLearnerConfirmationRequest{ID: 4}, time.Second).Result()
		require.NoError(t, err)
		confirmation := result.(clusterstore.RaftRuntimeLearnerConfirmation)
		require.NoError(t, confirmation.Err)
		return confirmation
	}
	require.Eventually(t, func() bool { return confirmed().Confirmed }, 3*time.Second, 5*time.Millisecond)
	require.Equal(t, reserved.Index, confirmed().Revision)
	require.GreaterOrEqual(t, confirmed().Applied, reserved.Index)
	if compact {
		snapshot, err := source.CoordinationStatus(time.Second).Result()
		require.NoError(t, err)
		require.Eventually(t, func() bool { return status().BaseIndex >= snapshot.Applied }, 3*time.Second, 5*time.Millisecond)
		result, err := system.Ask(ref, clusterstore.RaftRuntimeLocalGet{Key: "4"}, time.Second).Result()
		require.NoError(t, err)
		require.True(t, result.(clusterstore.RaftRuntimeRecord).Exists)
		require.Equal(t, bytes.Repeat([]byte("v"), 1<<20), result.(clusterstore.RaftRuntimeRecord).Value)
	}
	if admit {
		result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeAdmitLearner{ID: 4, ExpectedVersion: 1, Timeout: 2 * time.Second}, 3*time.Second).Result()
		require.NoError(t, err)
		admitted := result.(clusterstore.RaftRuntimeConfigurationResult)
		require.NoError(t, admitted.Err)
		require.EqualValues(t, 2, admitted.Version)
		require.Eventually(t, func() bool { return status().Learner && !status().Bootstrapping }, 3*time.Second, 5*time.Millisecond)
	}
	current := status()
	require.Equal(t, !admit, current.Bootstrapping)
	require.Equal(t, admit, current.Learner)
	require.False(t, current.Removed)
	require.Equal(t, clusterstore.RaftFollower, current.Role)
	if current.Applied > current.BaseIndex {
		result, err = system.Ask(ref, clusterstore.RaftRuntimeCompact{}, 3*time.Second).Result()
		require.NoError(t, err)
		require.NoError(t, result.(clusterstore.RaftRuntimeResult).Err)
	}
	require.NoError(t, system.Stop(3*time.Second))
	system, ref = start(false)
	require.Equal(t, registered.Index, status().RegistrationRevision)
	require.Equal(t, !admit, status().Bootstrapping)
	for round := range 2 {
		if round == 1 {
			require.NoError(t, source.Stop(3*time.Second))
			o.Create = false
			source = coordinationTestSystem(t, o)
			require.NoError(t, source.Start())
			waitCoordinationLeader(t, source)
		}
		key := fmt.Sprintf("after-restart-%d", round)
		result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: key, Value: []byte("value")}}, 6*time.Second).Result()
		require.NoError(t, err)
		require.NoError(t, result.(clusterstore.RaftRuntimeExecution).Err)
		require.Eventually(t, func() bool {
			result, err := system.Ask(ref, clusterstore.RaftRuntimeLocalGet{Key: key}, time.Second).Result()
			if err != nil {
				return false
			}
			record := result.(clusterstore.RaftRuntimeRecord)
			return record.Err == nil && record.Exists && bytes.Equal(record.Value, []byte("value"))
		}, 3*time.Second, 5*time.Millisecond, "round=%d, target=%+v", round, status())
		require.Equal(t, !admit, status().Bootstrapping)
		if admit {
			continue
		}
		require.Eventually(t, func() bool { return confirmed().Confirmed }, 3*time.Second, 5*time.Millisecond)
		leader, err := source.CoordinationStatus(time.Second).Result()
		require.NoError(t, err)
		require.Equal(t, leader.Term, confirmed().Term)
	}
	if admit {
		// 正式Learner追平后沿用现有晋升与联合多数派，不重新声明初始成员。
		require.Eventually(t, func() bool {
			result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeChangeConfiguration{ExpectedVersion: 2, Voters: []uint64{1, 4}, Timeout: time.Second}, 2*time.Second).Result()
			if err != nil {
				return false
			}
			changed := result.(clusterstore.RaftRuntimeConfigurationResult)
			if changed.Err != nil {
				return false
			}
			return changed.Version == 3
		}, 5*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool { return status().ConfigurationVersion == 3 && !status().Learner }, 3*time.Second, 5*time.Millisecond)
		// 两投票节点失去一人不能重新选主；保留原组多数派契约。
		require.Equal(t, clusterstore.RaftFollower, status().Role)
		result, err := system.Ask(ref, clusterstore.RaftRuntimeBootstrapRequest{ID: 4}, time.Second).Result()
		require.NoError(t, err)
		reexported := result.(clusterstore.RaftRuntimeBootstrap)
		require.NoError(t, reexported.Err)
		require.Equal(t, config, reexported.Config)
		require.True(t, reexported.Admitted)
		require.False(t, reexported.Removed)
		require.NoError(t, system.Stop(3*time.Second))
		system, ref = start(false)
		require.EqualValues(t, 3, status().ConfigurationVersion)
		require.False(t, status().Bootstrapping)
		require.False(t, status().Learner, "晋升后仍使用原引导身份恢复WAL")
		return
	}
	current = status()
	// 更高任期的合法选票请求也不能让待接纳副本投票或观察该任期。
	packet := clusterstore.RaftMessage{Cluster: group, Type: clusterstore.RaftVoteRequest, From: 1, To: 4, Term: current.Term + 10, Index: current.LastIndex, LogTerm: current.Term}
	data, err := clusterstore.EncodeRaftPacket(packet)
	require.NoError(t, err)
	source.TellWithSender(source.coordinationRef, ref, &clusterstore.RaftWire{Data: data})
	// 同连接后续复制用于确定前面的投票包已经进入接收流程，避免以睡眠猜测。
	packet = clusterstore.RaftMessage{Cluster: group, Type: clusterstore.RaftAppendRequest, From: 1, To: 4, Term: current.Term + 1, Request: 2, Index: current.LastIndex, LogTerm: current.Term, Commit: current.Commit}
	data, err = clusterstore.EncodeRaftPacket(packet)
	require.NoError(t, err)
	source.TellWithSender(source.coordinationRef, ref, &clusterstore.RaftWire{Data: data})
	require.Eventually(t, func() bool { return status().Term == current.Term+1 }, 3*time.Second, 5*time.Millisecond)
	require.True(t, status().Bootstrapping)
}
