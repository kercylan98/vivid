package actor

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestVirtualFailover_ObservationWindowAndCapacity(t *testing.T) {
	var observations virtualSessionObservations
	observations.limit = 2
	owner := clusterstore.VirtualOwner{InstanceID: [16]byte{1}, Address: "node.example:9001"}
	session := clusterstore.VirtualSession{Owner: owner, FailureTimeout: time.Second, Revision: 1}
	now := time.Now()
	require.False(t, observations.expired(session, now))
	require.False(t, observations.expired(session, now.Add(time.Second-time.Nanosecond)))
	require.True(t, observations.expired(session, now.Add(time.Second)))
	session.Revision++
	require.False(t, observations.expired(session, now.Add(2*time.Second)), "新续约重置完整观察窗口")
	for _, id := range []byte{2, 3} {
		session.Owner.InstanceID[0] = id
		require.False(t, observations.expired(session, now.Add(3*time.Second)))
	}
	session.Owner = owner
	require.False(t, observations.expired(session, now.Add(4*time.Second)), "观察被淘汰后必须从头等待")
	require.Len(t, observations.entries, 2)
}

func TestVirtualFailover_PublicCrashAndSameAddressRestart(t *testing.T) {
	address, control := admissionSystemAddress(t), admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), control)
	caller := publicVirtualSystem(t, control, testCoordinationOption(o), testVirtualRoutingOption(virtualClusterTestOptions{
		FirstCandidates: map[string]string{"worker": address}, Timeout: time.Second,
	}))
	waitCoordinationLeader(t, caller)
	command := exec.Command(os.Args[0], "-test.run=^TestVirtualRecovery_CrashProcess$", "-test.timeout=45s")
	command.Env = append(os.Environ(), "VIVID_RECOVERY_CHILD=1", "VIVID_RECOVERY_FAST=1", "VIVID_RECOVERY_ADDRESS="+address, "VIVID_RECOVERY_CONTROL="+control)
	stdout, err := command.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	ready := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if scanner.Text() == "VIVID_RECOVERY_READY" {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	require.True(t, receiveRetryResult(t, ready))
	identity := caller.Cluster().VirtualRef("worker", "one")
	require.NoError(t, caller.Ask(identity, caller.Ref(), 3*time.Second).Wait())
	before, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.NoError(t, command.Process.Kill())
	require.Error(t, command.Wait())
	waited = true
	restarted := publicVirtualSystem(t, address, testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members}), recoveryProvider())
	require.Eventually(t, func() bool {
		return caller.Ask(identity, caller.Ref(), 2*time.Second).Wait() == nil
	}, 5*time.Second, 30*time.Millisecond, "无需显式撤销，后续新调用按失效会话接管")
	after, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Greater(t, after.Generation, before.Generation)
	require.Equal(t, address, after.OwnerAddress)
	require.NotEqual(t, before.OwnerInstanceID, after.OwnerInstanceID)
	require.Equal(t, restarted.virtualCoordinator.cluster.client.currentOwner().InstanceID, after.OwnerInstanceID)
	old := clusterstore.VirtualOwner{Address: before.OwnerAddress, InstanceID: before.OwnerInstanceID}
	session, exists, err := caller.virtualCoordinator.cluster.client.readSession(context.Background(), old)
	require.NoError(t, err)
	require.True(t, exists)
	require.True(t, session.Fenced)
	session.Fenced = false
	_, err = caller.virtualCoordinator.cluster.client.writeSession(context.Background(), session)
	require.ErrorIs(t, err, clusterstore.ErrVirtualOwnershipConflict, "旧身份即使掌握最新墓碑版本也不能复活")
	require.ErrorIs(t, caller.revokeVirtualActorOwnership(before).Wait(), vivid.ErrorVirtualOwnershipConflict)
}

func newFailoverNetwork(t *testing.T) (*raftRuntimeNetwork, map[uint64]string) {
	t.Helper()
	n := newRaftRuntimeConfigurationAnchored(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}, true)
	t.Cleanup(func() {
		for id, system := range n.systems {
			if !system.requestsStopped() {
				require.NoError(t, system.Stop(3*time.Second))
			}
			delete(n.systems, id)
		}
	})
	members := make(map[uint64]string, 3)
	for id := uint64(1); id <= 3; id++ {
		require.NoError(t, n.systems[id].Stop(3*time.Second))
		members[id] = n.refs[id].GetAddress()
		n.refs[id], _ = NewRef(members[id], "/@coordination")
	}
	for id := uint64(1); id <= 3; id++ {
		o := coordinationTestConfig{GroupID: "runtime", NodeID: id, Members: members, Path: n.paths[id], HeartbeatInterval: 20 * time.Millisecond,
			ElectionMin: time.Second, ElectionMax: 2 * time.Second}
		n.systems[id] = publicVirtualSystem(t, n.backends[id], vivid.WithActorSystemRemoting(n.backends[id], members[id]), testCoordinationOption(o),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(id == 1), vivid.WithActorSystemClusterSeeds(members[1]), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond)))
		// 固定使用已启动的首节点加入，不让随机地址排序选中尚未就绪的种子。
		require.NoError(t, n.systems[id].clusterReady(3*time.Second).Wait())
	}
	n.leader(t, 1, 2, 3)
	return n, members
}

func newFailoverSystem(t *testing.T, n *raftRuntimeNetwork, id uint64, options virtualClusterTestOptions, provider virtualTestFactory) *System {
	t.Helper()
	return newRemoteControlSystemAt(t, n, id, nil, func(s *System) {
		testVirtualRoutingOption(options)(s.options)
		// 故障场景验证收敛，不以五毫秒全量成员传播构造额外负载。
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterGossipInterval(50 * time.Millisecond))(s.options)
		if provider != nil {
			s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", provider)}
		}
		s.virtualCoordinator.clusterError = s.initializeVirtualCluster()
	})
}

func TestVirtualFailover_TCPPartitionFencesOldOwnerAndAutomaticallyRejoins(t *testing.T) {
	n, members := newFailoverNetwork(t)
	// 此处验证隔离与接管语义，预算须覆盖 race 下多轮 TCP、会话续约和真实 WAL 提交。
	options := virtualClusterTestOptions{GroupID: "runtime", Members: members, Timeout: 2 * time.Second, HeartbeatInterval: 200 * time.Millisecond, FailureTimeout: time.Second}
	store := &activationFencedStore{versions: make(map[vivid.VirtualActorActivation]uint64), values: make(map[vivid.VirtualActorActivation]string)}
	blocked := make(chan activationContextObservation, 1)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	lateWrite := make(chan bool, 1)
	provider := virtualActorTestFactory(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch ctx.Message().(type) {
			case *Ref:
				ctx.Reply(ctx.Ref())
			case string:
				observation := observeActivation(ctx, "blocked")
				blocked <- observation
				<-release
				lateWrite <- store.write(observation.activation, "old write")
				ctx.Reply(true)
			}
		})
	})
	a := newFailoverSystem(t, n, 4, options, provider)
	b := newFailoverSystem(t, n, 5, options, provider)
	caller := newFailoverSystem(t, n, 6, options, nil)
	// 此场景演练已托管节点间的接管，先建立两端会话，不把备用端冷启动混入故障阶段。
	require.NoError(t, a.virtualCoordinator.cluster.client.session.ensure(context.Background()))
	require.NoError(t, b.virtualCoordinator.cluster.client.session.ensure(context.Background()))
	waitPlacementMembers(t, caller, a.Ref().GetAddress(), b.Ref().GetAddress())
	identity := caller.Cluster().VirtualRef("worker", "one")
	physical, err := caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	previous, next, previousID := a, b, uint64(4)
	if physical.(vivid.ActorRef).GetAddress() == b.Ref().GetAddress() {
		previous, next, previousID = b, a, 5
	}
	before, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	oldRequest := previous.Ask(physical.(vivid.ActorRef), "hold", 15*time.Second)
	observation := receiveRetryResult(t, blocked)
	require.True(t, store.write(observation.activation, "initial"))
	leader := n.leader(t, 1, 2, 3)
	n.partition(leader, previousID)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != leader {
			majority = append(majority, id)
		}
	}
	n.leader(t, majority...)
	require.Error(t, previous.Ask(previous.Cluster().VirtualRef("worker", "minority"), previous.Ref(), time.Second).Wait(), "少数派不能新建业务归属")
	require.Eventually(t, func() bool { return caller.Ask(identity, caller.Ref(), 3*time.Second).Wait() == nil }, 10*time.Second, 30*time.Millisecond)
	after, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Equal(t, next.Ref().GetAddress(), after.OwnerAddress)
	require.Greater(t, after.Generation, before.Generation)
	newActivation := after.VirtualActorActivation
	require.True(t, store.write(newActivation, "replacement"))
	oldOwner := clusterstore.VirtualOwner{Address: before.OwnerAddress, InstanceID: before.OwnerInstanceID}
	session, exists, err := caller.virtualCoordinator.cluster.client.readSession(context.Background(), oldOwner)
	require.NoError(t, err)
	require.True(t, exists)
	require.True(t, session.Fenced)
	n.partition()
	n.leader(t, 1, 2, 3)
	unblock()
	require.False(t, receiveRetryResult(t, lateWrite), "已开始的旧回调仍由资源端代次拒绝写入")
	require.NoError(t, oldRequest.Wait())
	require.Eventually(t, func() bool {
		c := previous.virtualCoordinator.cluster.client
		result := c.session.result.Load()
		return c.currentOwner().InstanceID != oldOwner.InstanceID && !c.session.fenced.Load() && result != nil && result.err == nil
	}, 5*time.Second, 10*time.Millisecond, "分区恢复后自动收尾旧会话并重新开放托管，无需重启进程")
	// 原物理引用不能重新执行；新会话只服务新的独立激活。
	previous.Tell(physical.(vivid.ActorRef), previous.Ref())
	rejoined := newFailoverSystem(t, n, 7, virtualClusterTestOptions{GroupID: "runtime", Members: members, FirstCandidates: map[string]string{"worker": previous.Ref().GetAddress()}}, nil)
	waitVirtualControlReady(t, previous, rejoined)
	// 新调用方使用默认五秒路由预算，外层等待也覆盖该完整预算。
	result, err := rejoined.Ask(rejoined.Cluster().VirtualRef("worker", "after-rejoin"), rejoined.Ref(), 6*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, previous.Ref().GetAddress(), result.(vivid.ActorRef).GetAddress())
	unchanged, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Equal(t, after, unchanged, "旧会话迟到收尾和重新开放都不能删除或继承新所有者归属")
}

func TestVirtualFailover_TCPUnknownFenceAndReleaseAreNotRetried(t *testing.T) {
	for _, dropped := range []int32{1, 2} {
		t.Run(map[int32]string{1: "fence", 2: "release"}[dropped], func(t *testing.T) {
			n := newRaftRuntimeNetwork(t, false, nil)
			leader := n.leader(t, 1, 2, 3)
			var enabled atomic.Bool
			var writes atomic.Int32
			lost := make(chan struct{}, 1)
			system := newRemoteControlSystem(t, n, func(p probeRequest) bool {
				if response, ok := p.message.(*clusterstore.RaftControlResponse); ok && response.Operation == clusterstore.RaftControlExecute && enabled.Load() {
					if writes.Add(1) == dropped {
						lost <- struct{}{}
						return true
					}
				}
				return false
			})
			client := remoteOwnershipClient(t, system, n)
			owner, err := clusterstore.NewVirtualOwner("dead.example:9001")
			require.NoError(t, err)
			session, err := client.writeSession(context.Background(), clusterstore.VirtualSession{Owner: owner, FailureTimeout: time.Second})
			require.NoError(t, err)
			change, err := clusterstore.ClaimVirtualOwnership("worker", "one", owner, 0)
			require.NoError(t, err)
			n.command(t, leader, change.Request(0).Command)
			ownership, exists, err := client.lookup(context.Background(), virtualKey{"worker", "one"})
			require.NoError(t, err)
			require.True(t, exists)
			require.False(t, client.observations.expired(session, time.Now().Add(-2*time.Second)))
			enabled.Store(true)
			// 先确认目标回执确实被拦截，再取消等待，避免在正常刷盘前就耗尽故障预算。
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			type recoveryResult struct {
				recovered bool
				err       error
			}
			finished := make(chan recoveryResult, 1)
			go func() {
				recovered, err := client.recoverOwnership(ctx, ownership)
				finished <- recoveryResult{recovered, err}
			}()
			receiveRetryResult(t, lost)
			cancel()
			result := receiveRetryResult(t, finished)
			require.False(t, result.recovered)
			require.ErrorIs(t, result.err, clusterstore.ErrRaftOutcomeUnknown)
			require.Equal(t, dropped, writes.Load(), "未知步骤不重发，也不越过丢失封禁回执继续删除")
			enabled.Store(false)
			actual, exists, err := client.readSession(context.Background(), owner)
			require.NoError(t, err)
			require.True(t, exists)
			require.True(t, actual.Fenced)
			_, exists, err = client.lookup(context.Background(), virtualKey{"worker", "one"})
			require.NoError(t, err)
			require.Equal(t, dropped == 1, exists)
		})
	}
}

func TestVirtualFailover_TCPUnknownRenewalReadsBeforeContinuing(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	var enabled, dropped atomic.Bool
	var reads atomic.Int32
	type renewalObservation struct {
		index uint64
		reads int32
	}
	lost, continued := make(chan probeRequest, 1), make(chan renewalObservation, 8)
	s := newRemoteControlSystem(t, n, func(p probeRequest) bool {
		if response, ok := p.message.(*clusterstore.RaftControlResponse); ok && enabled.Load() {
			if response.Operation == clusterstore.RaftControlGet && dropped.Load() && response.Err() == nil {
				reads.Add(1)
			}
			if response.Operation == clusterstore.RaftControlExecute && response.Err() == nil && response.Applied {
				if dropped.CompareAndSwap(false, true) {
					lost <- p
					return true
				}
				continued <- renewalObservation{response.Index, reads.Load()}
			}
		}
		return false
	})
	c := remoteOwnershipClient(t, s, n)
	c.session.interval, c.session.timeout = 30*time.Millisecond, 2*time.Second
	require.NoError(t, c.session.ensure(context.Background()))
	enabled.Store(true)
	late := receiveRetryResult(t, lost)
	index := late.message.(*clusterstore.RaftControlResponse).Index
	// 实际续约已提交且回执被保留后，只结束这一次等待，不用短墙钟预算覆盖正常 WAL。
	receiver, err := ParseRef(late.receiver)
	require.NoError(t, err)
	pending, exists := s.actorContexts.Load(receiver.GetPath())
	require.True(t, exists, "被保留的续约回执仍有独立等待者")
	waiter, ok := pending.(interface{ Close(error) })
	require.True(t, ok)
	waiter.Close(context.DeadlineExceeded)
	next := receiveRetryResult(t, continued)
	enabled.Store(false)
	require.Greater(t, next.index, index)
	require.Positive(t, next.reads, "新的成功续约之前必须已收到当前会话的读取回执，不盲目重发旧版本")
	session, exists, err := c.readSession(context.Background(), c.currentOwner())
	require.NoError(t, err)
	require.True(t, exists)
	require.False(t, session.Fenced)
	require.NoError(t, s.Stop(3*time.Second))
	select {
	case <-c.session.done:
	case <-time.After(time.Second):
		t.Fatal("系统停止后续约任务必须结束")
	}
}

func TestVirtualFailover_TCPConcurrentReclaimPreservesNextGeneration(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	s := newRemoteControlSystem(t, n, nil)
	c := remoteOwnershipClient(t, s, n)
	owner, err := clusterstore.NewVirtualOwner("dead.example:9001")
	require.NoError(t, err)
	session, err := c.writeSession(context.Background(), clusterstore.VirtualSession{Owner: owner, FailureTimeout: time.Second})
	require.NoError(t, err)
	change, err := clusterstore.ClaimVirtualOwnership("worker", "one", owner, 0)
	require.NoError(t, err)
	n.command(t, leader, change.Request(0).Command)
	session.Fenced = true
	_, err = c.writeSession(context.Background(), session)
	require.NoError(t, err)
	ownership, _, err := c.lookup(context.Background(), virtualKey{"worker", "one"})
	require.NoError(t, err)
	var group sync.WaitGroup
	var successes atomic.Int32
	failures := make(chan error, 8)
	for range 8 {
		group.Go(func() {
			ok, err := c.recoverOwnership(context.Background(), ownership)
			if ok {
				successes.Add(1)
			} else {
				failures <- err
			}
		})
	}
	group.Wait()
	close(failures)
	require.EqualValues(t, 1, successes.Load())
	for err := range failures {
		// 真实 TCP 竞争还可能遇到换届或超时；不能把这些结果当作已经明确比较失败。
		require.True(t, errors.Is(err, clusterstore.ErrVirtualOwnershipConflict) || errors.Is(err, clusterstore.ErrRaftNotLeader) ||
			errors.Is(err, clusterstore.ErrRaftOutcomeUnknown) || errors.Is(err, context.DeadlineExceeded), "回收返回意外错误: %v", err)
	}
	_, exists, err := c.lookup(context.Background(), virtualKey{"worker", "one"})
	require.NoError(t, err)
	require.False(t, exists, "单次回收请求结束后，以一致性读取核对原归属确已释放，不重发未知删除")
	replacement, err := clusterstore.NewVirtualOwner("new.example:9001")
	require.NoError(t, err)
	openOwnershipSession(t, n.systems[leader], n.refs[leader], replacement)
	change, err = clusterstore.ClaimVirtualOwnership("worker", "one", replacement, 0)
	require.NoError(t, err)
	n.command(t, leader, change.Request(0).Command)
	_, err = c.recoverOwnership(context.Background(), ownership)
	require.ErrorIs(t, err, clusterstore.ErrVirtualOwnershipConflict)
	current, exists, err := c.lookup(context.Background(), virtualKey{"worker", "one"})
	require.NoError(t, err)
	require.True(t, exists)
	require.Greater(t, current.Generation, ownership.Generation)
	require.Equal(t, replacement, current.Owner)
}

func TestVirtualFailover_TCPReclaimedSessionRechecksOwnership(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	s := newRemoteControlSystem(t, n, nil)
	c := remoteOwnershipClient(t, s, n)
	owner, err := clusterstore.NewVirtualOwner("dead.example:9001")
	require.NoError(t, err)
	session, err := c.writeSession(context.Background(), clusterstore.VirtualSession{Owner: owner, FailureTimeout: time.Second})
	require.NoError(t, err)
	change, err := clusterstore.ClaimVirtualOwnership("worker", "reclaimed", owner, 0)
	require.NoError(t, err)
	n.command(t, leader, change.Request(0).Command)
	ownership, exists, err := c.lookup(context.Background(), virtualKey{"worker", "reclaimed"})
	require.NoError(t, err)
	require.True(t, exists)
	session.Fenced = true
	session, err = c.writeSession(context.Background(), session)
	require.NoError(t, err)
	position := session.Revision
	for range 256 {
		next, err := clusterstore.NewVirtualOwner("dead.example:9001")
		require.NoError(t, err)
		pending := clusterstore.VirtualSession{Owner: next, FailureTimeout: time.Second, OpenedAt: position}
		command, err := pending.Command()
		require.NoError(t, err)
		pending.Revision = n.command(t, leader, command)
		pending.Fenced = true
		command, err = pending.Command()
		require.NoError(t, err)
		position = n.command(t, leader, command)
	}
	_, exists, err = c.readSession(context.Background(), owner)
	require.NoError(t, err)
	require.False(t, exists)
	recovered, err := c.recoverOwnership(context.Background(), ownership)
	require.NoError(t, err)
	require.True(t, recovered, "旧归属查询后发生整会话回收仍能继续恢复")
	replacement, err := clusterstore.NewVirtualOwner("new.example:9001")
	require.NoError(t, err)
	_, err = c.writeSession(context.Background(), clusterstore.VirtualSession{Owner: replacement, FailureTimeout: time.Second, OpenedAt: position})
	require.NoError(t, err)
	change, err = clusterstore.ClaimVirtualOwnership("worker", "reclaimed", replacement, 0)
	require.NoError(t, err)
	n.command(t, leader, change.Request(0).Command)
	recovered, err = c.recoverOwnership(context.Background(), ownership)
	require.False(t, recovered)
	require.ErrorIs(t, err, clusterstore.ErrVirtualOwnershipConflict)
	current, exists, err := c.lookup(context.Background(), virtualKey{"worker", "reclaimed"})
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, replacement, current.Owner, "旧恢复不得删除已经换代的归属")
}

func TestVirtualFailover_DrainDoesNotReopenFencedHost(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	s := publicVirtualSystem(t, address, testCoordinationOption(o), testVirtualRoutingOption(virtualClusterTestOptions{
		HeartbeatInterval: time.Hour, FailureTimeout: 3 * time.Hour,
	}), recoveryProvider())
	waitCoordinationLeader(t, s)
	require.NoError(t, s.Ask(s.Cluster().VirtualRef("worker", "one"), s.Ref(), 3*time.Second).Wait())
	c := s.virtualCoordinator.cluster.client
	owner := c.currentOwner()
	require.NoError(t, s.drainVirtualActors(3*time.Second))
	session, exists, err := c.readSession(context.Background(), owner)
	require.NoError(t, err)
	require.True(t, exists)
	session.Fenced = true
	_, err = c.writeSession(context.Background(), session)
	require.NoError(t, err)
	c.session.wake <- struct{}{}
	require.Eventually(t, func() bool { return c.session.fenced.Load() }, time.Second, time.Millisecond)
	// 再唤醒一轮，已完成排空仍阻止会话轮换和托管重开。
	c.session.wake <- struct{}{}
	require.Equal(t, owner, c.currentOwner())
	require.Error(t, s.Ask(s.Cluster().VirtualRef("worker", "new"), s.Ref(), time.Second).Wait())
	require.Equal(t, owner, c.currentOwner())
	require.NoError(t, s.Stop(3*time.Second))
	select {
	case <-c.session.done:
	default:
		t.Fatal("Stop 返回前须等待本系统续约任务结束")
	}
	require.ErrorIs(t, c.session.ensure(context.Background()), vivid.ErrorActorSystemStopped)
}

func TestVirtualFailover_TCPFencedSessionClearsQuiescentRecovery(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	var drop atomic.Bool
	lost := make(chan struct{}, 1)
	var client *virtualOwnershipClient
	s := newRemoteControlSystem(t, n, func(request probeRequest) bool {
		if response, ok := request.message.(*clusterstore.RaftControlResponse); ok && drop.Load() && response.Operation == clusterstore.RaftControlExecute {
			select {
			case lost <- struct{}{}:
			default:
			}
			return true
		}
		return false
	}, func(s *System) {
		owner, err := clusterstore.NewVirtualOwner(s.options.RemotingAdvertiseAddress)
		require.NoError(t, err)
		client, err = newVirtualOwnershipClient(s, clusterstore.RaftConfig{GroupID: "runtime", NodeID: 1, Voters: []uint64{1, 2, 3}}, n.refs, owner)
		require.NoError(t, err)
		require.NoError(t, s.virtualCoordinator.configureOwnership(client, 2*time.Second))
		client.session.interval = time.Hour
		s.virtualCoordinator.options.IdleTimeout = time.Hour
		s.virtualCoordinator.options.ActivationLimit = 1
		s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", virtualActorTestFactory(func(string, string) vivid.Actor {
			return vivid.ActorFN(virtualReply)
		}))}
	})
	require.NoError(t, s.Ask(s.Cluster().VirtualRef("worker", "one"), 1, 3*time.Second).Wait())
	owner := client.currentOwner()
	drop.Store(true)
	expireVirtualMailbox(waitVirtualMailbox(t, s, "one"))
	receiveRetryResult(t, lost)
	require.Eventually(t, func() bool {
		v := s.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		entry := v.entries[virtualKey{"worker", "one"}]
		return v.running == 0 && entry != nil && entry.ownership != nil && entry.ownership.recovering
	}, 4*time.Second, 10*time.Millisecond)
	drop.Store(false)
	require.False(t, client.session.rotateOwner(), "仅结果未知不能删除证据或轮换健康会话")
	require.ErrorIs(t, s.Ask(s.Cluster().VirtualRef("worker", "two"), 1).Wait(), vivid.ErrorVirtualActivationLimitReached)
	session, exists, err := client.readSession(context.Background(), owner)
	require.NoError(t, err)
	require.True(t, exists)
	session.Fenced = true
	_, err = client.writeSession(context.Background(), session)
	require.NoError(t, err)
	client.session.wake <- struct{}{}
	require.Eventually(t, func() bool { return client.session.fenced.Load() }, 3*time.Second, 10*time.Millisecond)
	client.session.wake <- struct{}{}
	require.Eventually(t, func() bool {
		result := client.session.result.Load()
		return client.currentOwner() != owner && !client.session.fenced.Load() && result != nil && result.err == nil
	}, 3*time.Second, 10*time.Millisecond, "永久封禁后无在途工作的恢复登记不能阻止新会话")
	require.NoError(t, s.Ask(s.Cluster().VirtualRef("worker", "two"), 1, 3*time.Second).Wait())
	session, exists, err = client.readSession(context.Background(), owner)
	require.NoError(t, err)
	require.True(t, exists)
	require.True(t, session.Fenced, "轮换不能复活旧会话")
}
