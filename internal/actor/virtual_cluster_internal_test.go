package actor

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/stretchr/testify/require"
)

type virtualClusterTestOptions struct {
	GroupID                           string
	Members                           map[uint64]string
	FirstCandidates                   map[string]string
	CacheCapacity, RoutingConcurrency int
	Timeout                           time.Duration
	HeartbeatInterval, FailureTimeout time.Duration
	GossipInterval                    time.Duration
}

func testVirtualRoutingOption(o virtualClusterTestOptions) vivid.ActorSystemOption {
	if o.GossipInterval == 0 {
		o.GossipInterval = 5 * time.Millisecond
	}
	options := []vivid.ActorSystemClusterOption{vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(o.GossipInterval), vivid.WithActorSystemClusterGracefulShutdownTimeout(300 * time.Millisecond),
		vivid.WithActorSystemClusterVirtualActors(vivid.VirtualActorRoutingOptions{FirstCandidates: o.FirstCandidates,
			CacheCapacity: o.CacheCapacity, RoutingConcurrency: o.RoutingConcurrency, Timeout: o.Timeout,
			HeartbeatInterval: o.HeartbeatInterval, FailureTimeout: o.FailureTimeout})}
	if o.GroupID != "" {
		options = append(options, vivid.WithActorSystemClusterName(o.GroupID))
	}
	if o.Members != nil {
		options = append(options, vivid.WithActorSystemClusterCoordinationMembers(o.Members))
	}
	return vivid.WithActorSystemClusterOptions(options...)
}

func publicVirtualSystem(t testing.TB, address string, options ...vivid.ActorSystemOption) *System {
	t.Helper()
	s := NewSystem(append([]vivid.ActorSystemOption{vivid.WithActorSystemRemoting(address), vivid.WithActorSystemLogger(&loggerProbe{})}, options...)...)
	require.NoError(t, s.Start())
	t.Cleanup(func() {
		if !s.requestsStopped() {
			require.NoError(t, s.Stop(5*time.Second))
		}
	})
	return s
}

func waitVirtualControlReady(t testing.TB, systems ...*System) {
	t.Helper()
	for _, system := range systems {
		client := system.virtualCoordinator.cluster.client
		// 业务准入不是启动重试；先以只读请求确认该调用方的真实控制链路可用。
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result, err := client.control.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "virtual-test-ready")
			return err == nil && result.Record().Err == nil
		}, 3*time.Second, 10*time.Millisecond)
		if len(system.options.VirtualActorProviders) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := client.session.ensure(ctx)
			cancel()
			require.NoError(t, err)
		}
	}
}

func TestVirtualCluster_PublicTellAskAndManagedRelease(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	var calls atomic.Int32
	seen := make(chan routedObservation, 16)
	// 协调与业务可同系统托管，公开配置省略组时复制托管组；客户端不注册 Provider。
	owner := publicVirtualSystem(t, address, testCoordinationOption(o),
		testVirtualRoutingOption(virtualClusterTestOptions{FirstCandidates: map[string]string{"worker": address}}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(kind, name string) vivid.Actor {
			calls.Add(1)
			return vivid.ActorFN(func(ctx vivid.ActorContext) {
				if payload, ok := ctx.Message().(*Ref); ok {
					seen <- routedObservation{ctx.Sender().String(), payload.String()}
					ctx.Reply(ctx.Ref())
				}
			})
		})))
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{
		GroupID: o.GroupID, Members: o.Members, FirstCandidates: map[string]string{"worker": address}, RoutingConcurrency: 32,
	}))
	api := caller
	identity := api.Cluster().VirtualRef("worker", "one")
	physical, err := api.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, address, physical.(vivid.ActorRef).GetAddress())
	receiveRetryResult(t, seen)
	var requests []vivid.Future[vivid.Message]
	for range 8 {
		requests = append(requests, api.Ask(identity.Clone(), caller.Ref(), 3*time.Second))
	}
	for _, request := range requests {
		value, err := request.Result()
		require.NoError(t, err)
		require.True(t, physical.(vivid.ActorRef).Equals(value.(vivid.ActorRef)))
		receiveRetryResult(t, seen)
	}
	require.EqualValues(t, 1, calls.Load())
	// Actor 内 Tell 保留业务发送方，回复进入它自己的邮箱。
	replies := make(chan string, 1)
	sender, err := caller.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch value := ctx.Message().(type) {
		case string:
			ctx.Tell(identity, ctx.Ref())
		case *Ref:
			replies <- value.String()
		}
	}))
	require.NoError(t, err)
	api.Tell(sender, "send")
	require.Equal(t, routedObservation{sender.String(), sender.String()}, receiveRetryResult(t, seen))
	require.Equal(t, physical.(vivid.ActorRef).String(), receiveRetryResult(t, replies))
	// 本机逻辑投递也经过路由，不能绕过归属准入重新激活。
	_, err = owner.Ask(owner.Cluster().VirtualRef("worker", "one"), caller.Ref(), time.Second).Result()
	require.NoError(t, err)
	receiveRetryResult(t, seen)
	require.NoError(t, owner.Stop(5*time.Second))
	// 真正关闭后恢复 WAL，确认业务终止后的释放先于协调节点停止。
	o.Create = false
	recovered := publicVirtualSystem(t, address, testCoordinationOption(o))
	result, err := recovered.Ask(recovered.coordinationRef, clusterstore.RaftRuntimeLocalGet{Key: "virtual:worker/one"}, time.Second).Result()
	require.NoError(t, err)
	require.False(t, result.(clusterstore.RaftRuntimeRecord).Exists, "不能只用状态查询成功代替归属释放验证")
}

func TestVirtualCluster_BoundedCancellationAndStop(t *testing.T) {
	for _, finish := range []string{"close", "timeout", "stop"} {
		t.Run(finish, func(t *testing.T) {
			s := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{
				GroupID: "test", Members: map[uint64]string{1: "127.0.0.1:1"}, RoutingConcurrency: 1, Timeout: time.Second,
			}))
			entered, canceled := make(chan struct{}, 1), make(chan struct{}, 1)
			var sends atomic.Int32
			s.virtualCoordinator.cluster.router.backend = &routerTestBackend{
				lookupFn: func(ctx context.Context, key virtualKey) (clusterstore.VirtualOwnership, bool, error) {
					entered <- struct{}{}
					<-ctx.Done()
					canceled <- struct{}{}
					return clusterstore.VirtualOwnership{}, false, ctx.Err()
				},
				deliverFn: func(context.Context, clusterstore.VirtualOwnership, vivid.ActorRef, vivid.Message) (virtual.DeliveryStatus, error) {
					sends.Add(1)
					return virtual.DeliveryAccepted, nil
				},
			}
			timeout := time.Duration(0)
			if finish == "timeout" {
				timeout = 50 * time.Millisecond
			}
			request := s.Ask(s.Cluster().VirtualRef("worker", "one"), s.Ref(), timeout)
			receiveRetryResult(t, entered)
			for range 32 {
				require.ErrorIs(t, s.Ask(s.Cluster().VirtualRef("worker", "two"), s.Ref()).Wait(), vivid.ErrorVirtualRouteOverloaded)
			}
			switch finish {
			case "close":
				request.Close(context.Canceled)
				require.ErrorIs(t, request.Wait(), context.Canceled)
			case "timeout":
				require.ErrorIs(t, request.Wait(), vivid.ErrorFutureTimeout)
			case "stop":
				require.NoError(t, s.Stop(3*time.Second))
				require.ErrorIs(t, request.Wait(), vivid.ErrorActorSystemStopped)
			}
			receiveRetryResult(t, canceled)
			require.Eventually(t, func() bool { return len(s.virtualCoordinator.cluster.router.slots) == 0 }, time.Second, time.Millisecond)
			require.Zero(t, sends.Load())
		})
	}
}

func TestVirtualCluster_PublicErrorsAndUnknownNoResend(t *testing.T) {
	for _, failure := range []error{errVirtualDeliveryUnknown, errVirtualActivationUnknown, clusterstore.ErrRaftOutcomeUnknown, clusterstore.ErrVirtualOwnershipConflict, errVirtualRouteNotFound} {
		t.Run(failure.Error(), func(t *testing.T) {
			s := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{GroupID: "test", Members: map[uint64]string{1: "127.0.0.1:1"}}))
			owner, err := clusterstore.NewVirtualOwner(s.Ref().GetAddress())
			require.NoError(t, err)
			var sends atomic.Int32
			s.virtualCoordinator.cluster.router.backend = &routerTestBackend{
				lookupFn: func(context.Context, virtualKey) (clusterstore.VirtualOwnership, bool, error) {
					return clusterstore.VirtualOwnership{Kind: "worker", Name: "one", Owner: owner, Generation: 1}, true, nil
				},
				deliverFn: func(context.Context, clusterstore.VirtualOwnership, vivid.ActorRef, vivid.Message) (virtual.DeliveryStatus, error) {
					sends.Add(1)
					return 0, failure
				},
			}
			err = s.Ask(s.Cluster().VirtualRef("worker", "one"), s.Ref(), time.Second).Wait()
			expected := vivid.ErrorVirtualOutcomeUnknown
			if errors.Is(failure, clusterstore.ErrVirtualOwnershipConflict) {
				expected = vivid.ErrorVirtualOwnershipConflict
			} else if errors.Is(failure, errVirtualRouteNotFound) {
				expected = vivid.ErrorVirtualRouteUnavailable
			}
			require.ErrorIs(t, err, expected)
			require.ErrorIs(t, err, failure)
			require.EqualValues(t, 1, sends.Load())
		})
	}
}

func TestVirtualCluster_StartupRollbackAndNoFallback(t *testing.T) {
	for _, mode := range []string{"missing-group", "missing-remoting", "invalid-candidate"} {
		t.Run(mode, func(t *testing.T) {
			address := admissionSystemAddress(t)
			o := virtualClusterTestOptions{GroupID: "test", Members: map[uint64]string{1: address}}
			options := []vivid.ActorSystemOption{vivid.WithActorSystemRemoting(address), vivid.WithActorSystemLogger(&loggerProbe{})}
			switch mode {
			case "missing-group":
				o.GroupID = ""
			case "missing-remoting":
				options = append(options, vivid.WithActorSystemRemoting(""))
			case "invalid-candidate":
				o.FirstCandidates = map[string]string{"worker": "0.0.0.0:9000"}
			}
			s := NewSystem(append(options, testVirtualRoutingOption(o))...)
			require.ErrorIs(t, s.Start(), vivid.ErrorIllegalArgument)
			listener, err := net.Listen("tcp", address)
			require.NoError(t, err)
			require.NoError(t, listener.Close())
		})
	}
	var calls atomic.Int32
	s := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{GroupID: "missing", Members: map[uint64]string{1: "127.0.0.1:1"}}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
			calls.Add(1)
			return vivid.ActorFN(func(vivid.ActorContext) {})
		})))
	require.Error(t, s.Ask(s.Cluster().VirtualRef("worker", "one"), s.Ref(), time.Second).Wait())
	require.Zero(t, calls.Load(), "协调不可用不能降级成本地独立激活")
}

func TestVirtualCluster_DefaultDiscoverySeeds(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		options := []vivid.ActorSystemClusterOption{vivid.WithActorSystemClusterName("one"),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "127.0.0.1:9000", 2: " b.example:9002 ", 3: "a.example:9001"})}
		if explicit {
			options = append(options, vivid.WithActorSystemClusterSeeds("seed.example:9100"))
		}
		s := &System{options: vivid.NewActorSystemOptions(vivid.WithActorSystemRemoting("127.0.0.1:9000"), vivid.WithActorSystemClusterOptions(options...))}
		s.prepareClusterSeeds()
		expected := []string{"a.example:9001", "b.example:9002"}
		if explicit {
			expected = []string{"seed.example:9100"}
		}
		require.Equal(t, expected, s.options.ClusterOptions.Seeds)
		s.prepareClusterSeeds()
		require.Equal(t, expected, s.options.ClusterOptions.Seeds, "重复准备不追加或覆盖种子")
	}
}

func TestVirtualCluster_TCPLostAdmissionDoesNotResend(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	var handled atomic.Int32
	owner := publicVirtualSystem(t, address, testCoordinationOption(o),
		testVirtualRoutingOption(virtualClusterTestOptions{}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
			return vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(*Ref); ok {
					handled.Add(1) // 不回复业务，独立观察准入回执丢失。
				}
			})
		})))
	waitCoordinationLeader(t, owner)
	caller := NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}), vivid.WithActorSystemRemoting(admissionSystemAddress(t)),
		testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members,
			FirstCandidates: map[string]string{"worker": address}, Timeout: time.Second}))
	var lost atomic.Int32
	caller.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: caller.remotingEnvelopHandler, hold: func(p probeRequest) bool {
		if _, ok := p.message.(*virtual.DeliveryResult); ok {
			lost.Add(1)
			return true
		}
		return false
	}}
	require.NoError(t, caller.Start())
	t.Cleanup(func() {
		if !caller.requestsStopped() {
			require.NoError(t, caller.Stop(3*time.Second))
		}
	})
	err := caller.Ask(caller.Cluster().VirtualRef("worker", "lost"), caller.Ref(), 3*time.Second).Wait()
	require.ErrorIs(t, err, vivid.ErrorVirtualOutcomeUnknown)
	require.EqualValues(t, 1, lost.Load())
	require.EqualValues(t, 1, handled.Load())
	require.Eventually(t, func() bool { return len(caller.virtualCoordinator.cluster.router.slots) == 0 }, time.Second, time.Millisecond)
	require.NoError(t, caller.Stop(3*time.Second))
	require.EqualValues(t, 1, handled.Load(), "停止后核对最终计数，没有隐式重投")
}

func TestVirtualCluster_PublicThreeNodeLeaderChange(t *testing.T) {
	n := newRaftRuntimeConfigurationAnchored(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}, true)
	t.Cleanup(func() {
		for id, s := range n.systems {
			if !s.requestsStopped() {
				require.NoError(t, s.Stop(5*time.Second))
			}
			delete(n.systems, id)
		}
	})
	n.leader(t, 1, 2, 3)
	members := make(map[uint64]string, 3)
	for id := uint64(1); id <= 3; id++ {
		require.NoError(t, n.systems[id].Stop(3*time.Second))
		members[id] = n.refs[id].GetAddress()
		n.refs[id], _ = NewRef(members[id], "/@coordination")
	}
	for id := uint64(1); id <= 3; id++ {
		o := coordinationTestConfig{GroupID: "runtime", NodeID: id, Members: members, Path: n.paths[id],
			HeartbeatInterval: 20 * time.Millisecond, ElectionMin: 200 * time.Millisecond, ElectionMax: 400 * time.Millisecond}
		n.systems[id] = publicVirtualSystem(t, n.backends[id], vivid.WithActorSystemRemoting(n.backends[id], members[id]), testCoordinationOption(o),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(id == 1)))
	}
	leader := n.leader(t, 1, 2, 3)
	// 所有入口都经过代理，避免旧 Leader 主动连接业务节点后借双向会话绕过分区。
	addresses := make(map[uint64]string, 2)
	for id := uint64(4); id <= 5; id++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addresses[id], n.backends[id] = listener.Addr().String(), admissionSystemAddress(t)
		n.listeners = append(n.listeners, listener)
		n.mu.Lock()
		n.addresses[addresses[id]] = id
		n.mu.Unlock()
		n.wg.Add(1)
		go n.proxy(listener, n.backends[id], id)
	}
	address := addresses[4]
	var handled atomic.Int32
	owner := publicVirtualSystem(t, n.backends[4], vivid.WithActorSystemRemoting(n.backends[4], address),
		testVirtualRoutingOption(virtualClusterTestOptions{GroupID: "runtime", Members: members}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
			return vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(*Ref); ok {
					handled.Add(1)
					ctx.Reply(ctx.Ref())
				}
			})
		})))
	caller := publicVirtualSystem(t, n.backends[5], vivid.WithActorSystemRemoting(n.backends[5], addresses[5]), testVirtualRoutingOption(virtualClusterTestOptions{
		GroupID: "runtime", Members: members, FirstCandidates: map[string]string{"worker": address},
	}))
	// 同一份协调成员表也作为发现入口，验证投票节点和业务节点都能完成加入。
	for _, s := range []*System{n.systems[1], n.systems[2], n.systems[3], owner, caller} {
		require.NoError(t, s.Cluster().Ready(5*time.Second).Wait())
	}
	identity := caller.Cluster().VirtualRef("worker", "one")
	first, err := caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	n.partition(leader)
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != leader {
			majority = append(majority, id)
		}
	}
	next := n.leader(t, majority...)
	n.command(t, next, clusterstore.Command{Operation: clusterstore.Put, Key: "barrier", Value: []byte("committed")})
	second, err := caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.True(t, first.(vivid.ActorRef).Equals(second.(vivid.ActorRef)))
	n.partition()
	n.committed(t, n.status(t, next).Commit, 1, 2, 3)
	require.NoError(t, owner.Stop(5*time.Second))
	record := n.get(t, next, "virtual:worker/one")
	require.False(t, record.Exists)
	require.EqualValues(t, 2, handled.Load())
}
