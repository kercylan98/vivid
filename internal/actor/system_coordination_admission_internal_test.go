package actor

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestSystem_CoordinationAdmissionTCPAndSuccessor(t *testing.T) {
	address, targetAddress := admissionSystemAddress(t), admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), address)
	// 保留后继更快竞选的顺序，同时为带指针检查的真实 WAL 刷盘预留调度空间。
	o.ElectionMin, o.ElectionMax = 2*time.Second, 3*time.Second
	source := coordinationTestSystem(t, o, vivid.WithActorSystemDefaultAskTimeout(time.Nanosecond))
	require.NoError(t, source.Start())
	require.Eventually(t, func() bool {
		status, err := source.coordinationStatus(time.Second).Result()
		return err == nil && status.Role == vivid.CoordinationLeader
	}, 6*time.Second, 5*time.Millisecond)
	prepared, err := source.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 4, Address: targetAddress}).Result()
	require.NoError(t, err)
	request := clusterstore.CoordinationLearnerAdmission{ID: 4, ReservationRevision: prepared.ReservationRevision, ExpectedVersion: 1, Timeout: 5 * time.Second}
	// 目标尚未启动；同一请求等待复制及本任确认，不要求调用方轮询后重发写入。
	pending := source.admitCoordinationLearner(request)
	targetOptions := o
	targetOptions.NodeID, targetOptions.Path, targetOptions.Bootstrap = 4, filepath.Join(t.TempDir(), "target.wal"), prepared.Bootstrap
	targetOptions.ElectionMin, targetOptions.ElectionMax = 800*time.Millisecond, 1200*time.Millisecond
	target := coordinationTestSystem(t, targetOptions, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, target.Start())
	result, err := pending.Result()
	require.NoError(t, err, "接纳等待不能套用默认Ask超时")
	require.EqualValues(t, 2, result.Version)
	require.Positive(t, result.Index)
	require.Eventually(t, func() bool {
		status, err := target.coordinationStatus(time.Second).Result()
		return err == nil && status.Learner && !status.Bootstrapping && status.ConfigurationVersion == 2
	}, 5*time.Second, 5*time.Millisecond)
	state, err := source.coordinationLearner(4, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, clusterstore.CoordinationLearnerAdmitted, state.Phase)
	require.Nil(t, state.Bootstrap)
	_, err = source.admitCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationConflict)
	request.ExpectedVersion = 2
	_, err = source.admitCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationConflict, "已有身份不能再次接纳")
	_, err = target.admitCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotLeader)
	// 接纳后的副本仍使用原始声明和凭据恢复，随后由公开配置变更晋升。
	require.NoError(t, target.Stop(3*time.Second))
	targetOptions.Create = false
	target = coordinationTestSystem(t, targetOptions, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, target.Start())
	require.Eventually(t, func() bool {
		_, err = source.changeCoordinationConfiguration(vivid.CoordinationConfigurationChange{ExpectedVersion: 2, Voters: []uint64{1, 4}}).Result()
		if err != nil {
			require.ErrorIs(t, err, vivid.ErrorCoordinationLearnerNotReady)
		}
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
	callerAddress := admissionSystemAddress(t)
	var drop atomic.Bool
	var dropped atomic.Int32
	startCaller := func() *System {
		system := NewSystem(vivid.WithActorSystemRemoting(callerAddress), vivid.WithActorSystemLogger(&loggerProbe{}),
			testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members, FirstCandidates: map[string]string{"worker": callerAddress}}),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterSeeds(targetAddress)),
			vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(_, _ string) vivid.Actor { return vivid.ActorFN(virtualReply) })))
		system.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: system.remotingEnvelopHandler, hold: func(request probeRequest) bool {
			if response, ok := request.message.(*clusterstore.RaftControlResponse); ok && response.Operation == clusterstore.RaftControlExecute && drop.Load() {
				dropped.Add(1)
				return true
			}
			return false
		}}
		require.NoError(t, system.Start())
		t.Cleanup(func() {
			if !system.requestsStopped() {
				require.NoError(t, system.Stop(3*time.Second))
			}
		})
		return system
	}
	caller := startCaller()
	require.NoError(t, caller.Cluster().Ready(3*time.Second).Wait())
	require.NoError(t, caller.Ask(caller.Cluster().VirtualRef("worker", "before"), 1, 3*time.Second).Wait())
	require.Eventually(t, func() bool {
		status, err := target.coordinationStatus(time.Second).Result()
		return err == nil && status.ConfigurationVersion == 3 && !status.Joint
	}, 5*time.Second, 5*time.Millisecond)
	// 重启原Leader，由周期竞选选出新节点；不伪造投票或复制确认。
	require.NoError(t, source.Stop(3*time.Second))
	o.Create = false
	source = coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, target)
	require.NoError(t, caller.Ask(caller.Cluster().VirtualRef("worker", "after-election"), 2, 3*time.Second).Wait(), "旧入口须返回新增Leader的可信联络线索")
	_, err = target.changeCoordinationConfiguration(vivid.CoordinationConfigurationChange{ExpectedVersion: 3, Voters: []uint64{4}}).Result()
	require.NoError(t, err)
	require.NoError(t, source.Stop(3*time.Second))
	require.NoError(t, caller.Ask(caller.Cluster().VirtualRef("worker", "after-removal"), 3, 3*time.Second).Wait(), "已发现入口在初始节点退出后继续有效")
	require.NoError(t, caller.Stop(3*time.Second))
	caller = startCaller()
	require.NoError(t, caller.Cluster().Ready(3*time.Second).Wait())
	require.NoError(t, caller.Ask(caller.Cluster().VirtualRef("worker", "cold-client"), 4, 3*time.Second).Wait(), "新客户端须经成员视图寻找原始入口外的登记来源")
	drop.Store(true)
	lost, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	_, err = caller.virtualCoordinator.cluster.client.control.call(lost, clusterstore.RaftControlExecute, clusterstore.Command{Operation: clusterstore.Put, Key: "lost-after-discovery", Value: []byte("once")}, "")
	cancel()
	require.ErrorIs(t, err, clusterstore.ErrRaftOutcomeUnknown)
	require.EqualValues(t, 1, dropped.Load(), "动态发现后仍不得重发未知写入")
	drop.Store(false)
	response, err := caller.virtualCoordinator.cluster.client.control.call(context.Background(), clusterstore.RaftControlGet, clusterstore.Command{}, "lost-after-discovery")
	require.NoError(t, err)
	require.NoError(t, response.Err())
	require.True(t, response.Record().Exists)
	// 初始节点全部退出，新Leader仍可准备并接纳只知道初始锚点的新副本。
	newAddress := admissionSystemAddress(t)
	next, err := target.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 5, Address: newAddress}).Result()
	require.NoError(t, err)
	nextOptions := targetOptions
	nextOptions.NodeID, nextOptions.Path, nextOptions.Create, nextOptions.Bootstrap = 5, filepath.Join(t.TempDir(), "next.wal"), true, next.Bootstrap
	nextNode := coordinationTestSystem(t, nextOptions, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, nextNode.Start())
	_, err = target.admitCoordinationLearner(clusterstore.CoordinationLearnerAdmission{ID: 5, ReservationRevision: next.ReservationRevision, ExpectedVersion: 4}).Result()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		status, err := nextNode.coordinationStatus(time.Second).Result()
		return err == nil && status.ConfigurationVersion == 5 && status.Learner && !status.Bootstrapping
	}, 5*time.Second, 5*time.Millisecond)
}

func TestSystem_CoordinationAdmissionPartitionRecovery(t *testing.T) {
	n := &raftRuntimeNetwork{addresses: make(map[string]uint64), isolated: make(map[uint64]bool), links: make(map[*raftRuntimeLink]bool)}
	addresses, backends := make(map[uint64]string), make(map[uint64]string)
	for _, id := range []uint64{1, 4} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		n.listeners = append(n.listeners, listener)
		addresses[id], backends[id] = listener.Addr().String(), admissionSystemAddress(t)
		n.addresses[addresses[id]] = id
		n.wg.Add(1)
		go n.proxy(listener, backends[id], id)
	}
	var systems []*System
	t.Cleanup(func() {
		for _, system := range systems {
			if !system.requestsStopped() {
				require.NoError(t, system.Stop(3*time.Second))
			}
		}
		n.mu.Lock()
		n.closed = true
		for link := range n.links {
			_ = link.front.Close()
			_ = link.back.Close()
		}
		n.mu.Unlock()
		for _, listener := range n.listeners {
			_ = listener.Close()
		}
		n.wg.Wait()
	})
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), addresses[1])
	source := coordinationTestSystem(t, o, vivid.WithActorSystemRemoting(backends[1], addresses[1]),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	systems = append(systems, source)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	prepared, err := source.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 4, Address: addresses[4]}).Result()
	require.NoError(t, err)
	n.partition(4)
	o.NodeID, o.Path, o.Bootstrap = 4, filepath.Join(t.TempDir(), "target.wal"), prepared.Bootstrap
	target := coordinationTestSystem(t, o, vivid.WithActorSystemRemoting(backends[4], addresses[4]),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	systems = append(systems, target)
	require.NoError(t, target.Start())
	r := clusterstore.CoordinationLearnerAdmission{ID: 4, ReservationRevision: prepared.ReservationRevision, ExpectedVersion: 1, Timeout: 100 * time.Millisecond}
	_, err = source.admitCoordinationLearner(r).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationTimeout)
	require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	require.Eventually(t, func() bool { n.mu.Lock(); defer n.mu.Unlock(); return n.rejected > 0 }, time.Second, 5*time.Millisecond)
	state, err := source.coordinationLearner(4, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, clusterstore.CoordinationLearnerReserved, state.Phase)
	configuration, err := source.coordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, configuration.Stable.Version)
	require.Empty(t, configuration.Stable.Learners)
	n.partition()
	r.Timeout = 5 * time.Second
	result, err := source.admitCoordinationLearner(r).Result()
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Version)
	require.Eventually(t, func() bool {
		status, err := target.coordinationStatus(time.Second).Result()
		return err == nil && status.Learner && !status.Bootstrapping
	}, 3*time.Second, 5*time.Millisecond)
}

func TestSystem_CoordinationAdmissionLifecycle(t *testing.T) {
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), admissionSystemAddress(t))
	s := coordinationTestSystem(t, o)
	r := clusterstore.CoordinationLearnerAdmission{ID: 2, ReservationRevision: 3, ExpectedVersion: 1}
	_, err := s.admitCoordinationLearner(r).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, s.Start())
	waitCoordinationLeader(t, s)
	_, err = s.admitCoordinationLearner(clusterstore.CoordinationLearnerAdmission{}).Result()
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	_, err = s.admitCoordinationLearner(r).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationMemberNotRegistered)
	prepared, err := s.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 2, Address: admissionSystemAddress(t)}).Result()
	require.NoError(t, err)
	r.ReservationRevision = prepared.ReservationRevision
	pending := s.admitCoordinationLearner(r)
	// 同一发送入口后续配置请求确认前面的等待已经占住管理名额。
	_, err = s.changeCoordinationConfiguration(vivid.CoordinationConfigurationChange{ExpectedVersion: 1, Voters: []uint64{1}}).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationChangeInProgress)
	require.NoError(t, s.Stop(3*time.Second))
	_, err = pending.Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationUnavailable)
	require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	_, err = s.admitCoordinationLearner(r).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
	plain := NewSystem()
	require.NoError(t, plain.Start())
	defer plain.Stop(time.Second)
	_, err = plain.admitCoordinationLearner(r).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
}
