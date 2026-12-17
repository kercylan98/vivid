package actor

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func recoveryProvider() vivid.ActorSystemOption {
	return vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			if _, ok := ctx.Message().(*Ref); ok {
				ctx.Reply(ctx.Ref())
			}
		})
	}))
}

// TestVirtualRecovery_CrashProcess 是被父测试强制终止的真实所有者，不执行 Stop 释放归属。
func TestVirtualRecovery_CrashProcess(t *testing.T) {
	if os.Getenv("VIVID_RECOVERY_CHILD") != "1" {
		return
	}
	address, control := os.Getenv("VIVID_RECOVERY_ADDRESS"), os.Getenv("VIVID_RECOVERY_CONTROL")
	options := virtualClusterTestOptions{GroupID: "managed", Members: map[uint64]string{1: control}}
	if os.Getenv("VIVID_RECOVERY_FAST") == "1" {
		options.HeartbeatInterval, options.FailureTimeout = 50*time.Millisecond, 600*time.Millisecond
	}
	s := NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}), vivid.WithActorSystemRemoting(address),
		testVirtualRoutingOption(options), recoveryProvider())
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Println("VIVID_RECOVERY_READY")
	select {}
}

func TestVirtualRecovery_PublicCrashAndSameAddressRestart(t *testing.T) {
	address, control := admissionSystemAddress(t), admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), control)
	caller := publicVirtualSystem(t, control, testCoordinationOption(o), testVirtualRoutingOption(virtualClusterTestOptions{
		FirstCandidates: map[string]string{"worker": address},
	}))
	waitCoordinationLeader(t, caller)
	api := caller
	absent, err := api.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.False(t, absent.Exists)
	require.Equal(t, vivid.VirtualActorActivation{ClusterName: o.GroupID, Kind: "worker", Name: "one", Group: caller.virtualCoordinator.cluster.client.control.group}, absent.VirtualActorActivation)
	require.Zero(t, absent.OwnerInstanceID)
	command := exec.Command(os.Args[0], "-test.run=^TestVirtualRecovery_CrashProcess$", "-test.timeout=45s")
	command.Env = append(os.Environ(), "VIVID_RECOVERY_CHILD=1", "VIVID_RECOVERY_ADDRESS="+address, "VIVID_RECOVERY_CONTROL="+control)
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
	identity := api.Cluster().VirtualRef("worker", "one")
	require.NoError(t, api.Ask(identity, caller.Ref(), 3*time.Second).Wait())
	before, err := api.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.True(t, before.Exists)
	require.Positive(t, before.Generation)
	require.Equal(t, address, before.OwnerAddress)
	require.NoError(t, command.Process.Kill())
	require.Error(t, command.Wait(), "进程强制退出，不运行业务和归属收尾")
	waited = true
	owner := publicVirtualSystem(t, address, testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members}), recoveryProvider())
	current, err := api.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Equal(t, before, current, "同地址新启动不能自动继承或清理旧归属")
	require.NotEqual(t, before.OwnerInstanceID, owner.virtualCoordinator.gate.owner.InstanceID)
	require.Error(t, api.Ask(identity, caller.Ref(), 3*time.Second).Wait())
	// 旧进程已被父测试终止，才显式撤销；删除不会自动发送此前失败的业务消息。
	revoked, err := api.revokeVirtualActorOwnership(before).Result()
	require.NoError(t, err)
	require.True(t, revoked)
	absent, err = api.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.False(t, absent.Exists)
	require.NoError(t, api.Ask(identity, caller.Ref(), 3*time.Second).Wait())
	after, err := api.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Greater(t, after.Generation, before.Generation)
	require.Equal(t, owner.virtualCoordinator.gate.owner.InstanceID, after.OwnerInstanceID)
	require.ErrorIs(t, api.revokeVirtualActorOwnership(before).Wait(), vivid.ErrorVirtualOwnershipConflict)
	unchanged, err := api.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Equal(t, after, unchanged)
	for _, change := range []func(*vivid.VirtualActorOwnership){
		func(o *vivid.VirtualActorOwnership) { o.ClusterName = "another" },
		func(o *vivid.VirtualActorOwnership) { o.Exists = false },
		func(o *vivid.VirtualActorOwnership) { o.Generation = 0 },
		func(o *vivid.VirtualActorOwnership) { o.OwnerAddress = "0.0.0.0:1" },
		func(o *vivid.VirtualActorOwnership) { o.OwnerInstanceID = [16]byte{} },
	} {
		invalid := after
		change(&invalid)
		require.ErrorIs(t, api.revokeVirtualActorOwnership(invalid).Wait(), vivid.ErrorIllegalArgument)
	}
	modified := after
	modified.OwnerInstanceID[0] ^= 1
	require.ErrorIs(t, api.revokeVirtualActorOwnership(modified).Wait(), vivid.ErrorVirtualOwnershipConflict)
	require.NoError(t, owner.Stop(3*time.Second))
}

func TestVirtualRecovery_LifecycleCapacityAndCancellation(t *testing.T) {
	notStarted := NewSystem()
	require.ErrorIs(t, notStarted.lookupVirtualActorOwnership("worker", "one").Wait(), vivid.ErrorActorSystemNotStarted)
	s := publicVirtualSystem(t, admissionSystemAddress(t))
	require.ErrorIs(t, s.lookupVirtualActorOwnership("worker", "one").Wait(), vivid.ErrorVirtualRouteUnavailable)
	for _, finish := range []string{"close", "timeout", "stop"} {
		t.Run(finish, func(t *testing.T) {
			s := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{
				GroupID: "recovery", Members: map[uint64]string{1: "127.0.0.1:1"}, RoutingConcurrency: 1, Timeout: time.Second,
			}))
			entered, exited := make(chan struct{}), make(chan struct{})
			budget := []time.Duration(nil)
			if finish == "timeout" {
				budget = []time.Duration{40 * time.Millisecond}
			}
			request := virtualOwnershipOperation(s, budget, func(ctx context.Context, _ *virtualOwnershipClient) (bool, error) {
				close(entered)
				<-ctx.Done()
				close(exited)
				return false, ctx.Err()
			}, func() error { return nil })
			receiveRetryResult(t, entered)
			require.ErrorIs(t, s.lookupVirtualActorOwnership("worker", "one").Wait(), vivid.ErrorVirtualRouteOverloaded)
			require.ErrorIs(t, s.Ask(s.Cluster().VirtualRef("worker", "one"), s.Ref()).Wait(), vivid.ErrorVirtualRouteOverloaded)
			switch finish {
			case "close":
				request.Close(context.Canceled)
				require.ErrorIs(t, request.Wait(), context.Canceled)
			case "timeout":
				require.ErrorIs(t, request.Wait(), context.DeadlineExceeded)
			case "stop":
				require.NoError(t, s.Stop(3*time.Second))
				require.ErrorIs(t, request.Wait(), vivid.ErrorActorSystemStopped)
				require.ErrorIs(t, s.lookupVirtualActorOwnership("worker", "one").Wait(), vivid.ErrorActorSystemStopped)
			}
			receiveRetryResult(t, exited)
			require.Eventually(t, func() bool { return len(s.virtualCoordinator.cluster.router.slots) == 0 }, time.Second, time.Millisecond)
		})
	}
}

func TestVirtualRecovery_TCPLostRevokeReplyAndConcurrentReplacement(t *testing.T) {
	for _, scenario := range []string{"lost reply", "stop", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			address := admissionSystemAddress(t)
			o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
			control := NewSystem(vivid.WithActorSystemRemoting(address), vivid.WithActorSystemLogger(&loggerProbe{}), testCoordinationOption(o))
			var writes atomic.Int32
			control.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: control.remotingEnvelopHandler, hold: func(p probeRequest) bool {
				if request, ok := p.message.(*clusterstore.RaftControlRequest); ok && request.Operation == clusterstore.RaftControlExecute {
					writes.Add(1)
				}
				return false
			}}
			require.NoError(t, control.Start())
			t.Cleanup(func() { require.NoError(t, control.Stop(3*time.Second)) })
			waitCoordinationLeader(t, control)
			caller := NewSystem(vivid.WithActorSystemRemoting(admissionSystemAddress(t)), vivid.WithActorSystemLogger(&loggerProbe{}),
				testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members}))
			var hold atomic.Bool
			late := make(chan probeRequest, 2)
			handler := &controlEnvelopHandler{NetworkEnvelopHandler: caller.remotingEnvelopHandler, hold: func(p probeRequest) bool {
				response, ok := p.message.(*clusterstore.RaftControlResponse)
				if ok && hold.Load() && (scenario != "replacement" && response.Operation == clusterstore.RaftControlExecute || scenario == "replacement" && response.Operation == clusterstore.RaftControlGet) {
					late <- p
					return true
				}
				return false
			}}
			caller.remotingEnvelopHandler = handler
			require.NoError(t, caller.Start())
			t.Cleanup(func() {
				if !caller.requestsStopped() {
					require.NoError(t, caller.Stop(3*time.Second))
				}
			})
			owner, err := clusterstore.NewVirtualOwner("127.0.0.1:1")
			require.NoError(t, err)
			openOwnershipSession(t, control, control.coordinationRef, owner)
			change, err := clusterstore.ClaimVirtualOwnership("worker", "one", owner, 0)
			require.NoError(t, err)
			execute := func(change clusterstore.VirtualOwnershipChange) clusterstore.VirtualOwnership {
				result, err := control.Ask(control.coordinationRef, change.Request(time.Second), time.Second).Result()
				require.NoError(t, err)
				value, err := change.Result(result.(clusterstore.RaftRuntimeExecution))
				require.NoError(t, err)
				return value
			}
			first := execute(change)
			before, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
			require.NoError(t, err)
			hold.Store(true)
			request := caller.revokeVirtualActorOwnership(before, time.Second)
			pending := receiveRetryResult(t, late)
			if scenario == "stop" {
				require.NoError(t, caller.Stop(3*time.Second))
				require.ErrorIs(t, request.Wait(), vivid.ErrorActorSystemStopped)
				require.ErrorIs(t, request.Wait(), vivid.ErrorVirtualOutcomeUnknown, "停止原因不能掩盖已经发出的未知删除")
				result, err := control.Ask(control.coordinationRef, clusterstore.RaftRuntimeLocalGet{Key: "virtual:worker/one"}, time.Second).Result()
				require.NoError(t, err)
				require.False(t, result.(clusterstore.RaftRuntimeRecord).Exists)
				require.EqualValues(t, 1, writes.Load())
			} else if scenario == "lost reply" {
				require.ErrorIs(t, request.Wait(), vivid.ErrorVirtualOutcomeUnknown)
				hold.Store(false)
				after, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
				require.NoError(t, err)
				require.False(t, after.Exists, "丢失回执仍可能已经提交删除")
				require.EqualValues(t, 1, writes.Load(), "未知删除不自动重发")
				require.ErrorIs(t, caller.revokeVirtualActorOwnership(before).Wait(), vivid.ErrorVirtualOwnershipConflict)
				require.EqualValues(t, 1, writes.Load(), "独立调用复核不存在后也不再删除")
			} else {
				// 读取已完成但回执尚未消费时改派；不能只依赖读取时的完整快照比较。
				change, err = clusterstore.ClaimVirtualOwnership("worker", "one", owner, first.Generation)
				require.NoError(t, err)
				replacement := execute(change)
				hold.Store(false)
				require.NoError(t, handler.NetworkEnvelopHandler.HandleRemotingEnvelop(pending.system, pending.sender, pending.receiver, pending.message))
				require.ErrorIs(t, request.Wait(), vivid.ErrorVirtualOwnershipConflict)
				after, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
				require.NoError(t, err)
				require.Equal(t, replacement.Generation, after.Generation)
				require.True(t, after.Exists)
				require.EqualValues(t, 1, writes.Load())
			}
		})
	}
}

func TestVirtualRecovery_ThreeNodeMajorityRequired(t *testing.T) {
	n := newRaftRuntimeConfigurationAnchored(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}, true)
	t.Cleanup(func() {
		for id, s := range n.systems {
			if !s.requestsStopped() {
				require.NoError(t, s.Stop(3*time.Second))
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
		o := coordinationTestConfig{GroupID: "runtime", NodeID: id, Members: members, Path: n.paths[id],
			HeartbeatInterval: 20 * time.Millisecond, ElectionMin: 200 * time.Millisecond, ElectionMax: 400 * time.Millisecond}
		n.systems[id] = publicVirtualSystem(t, n.backends[id], vivid.WithActorSystemRemoting(n.backends[id], members[id]),
			testCoordinationOption(o), testVirtualRoutingOption(virtualClusterTestOptions{}),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(id == 1)))
	}
	leader := n.leader(t, 1, 2, 3)
	for _, s := range n.systems {
		require.NoError(t, s.clusterReady(3*time.Second).Wait())
	}
	owner, err := clusterstore.NewVirtualOwner("127.0.0.1:1")
	require.NoError(t, err)
	openOwnershipSession(t, n.systems[leader], n.refs[leader], owner)
	change, err := clusterstore.ClaimVirtualOwnership("worker", "one", owner, 0)
	require.NoError(t, err)
	n.command(t, leader, change.Request(time.Second).Command)
	before, err := n.systems[leader].lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.True(t, before.Exists)
	n.partition(leader)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != leader {
			majority = append(majority, id)
		}
	}
	next := n.leader(t, majority...)
	n.command(t, next, clusterstore.Command{Operation: clusterstore.Put, Key: "barrier", Value: []byte("ready")})
	require.Error(t, n.systems[leader].revokeVirtualActorOwnership(before, 300*time.Millisecond).Wait(), "少数派不能完成复核和撤销")
	current, err := n.systems[next].lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Equal(t, before, current)
	require.NoError(t, n.systems[next].revokeVirtualActorOwnership(current).Wait())
	n.partition()
	n.committed(t, n.status(t, next).Commit, 1, 2, 3)
	after, err := n.systems[leader].lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.False(t, after.Exists)
}
