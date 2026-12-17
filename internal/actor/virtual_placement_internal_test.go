package actor

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/stretchr/testify/require"
)

func waitPlacementMembers(t testing.TB, s *System, addresses ...string) []vivid.ClusterMember {
	t.Helper()
	require.NoError(t, s.clusterReady(3*time.Second).Wait())
	var members []vivid.ClusterMember
	require.Eventually(t, func() bool {
		snapshot, err := s.clusterSnapshot(time.Second).Result()
		if err != nil {
			return false
		}
		members = snapshot.Members()
		for _, address := range addresses {
			if !slices.ContainsFunc(members, func(m vivid.ClusterMember) bool {
				return m.Address == address && m.Status == vivid.ClusterMemberStatusUp
			}) {
				return false
			}
		}
		return true
	}, 3*time.Second, 5*time.Millisecond)
	return members
}

func TestVirtualPlacement_CandidatesAreOnlyContactHints(t *testing.T) {
	key := virtualKey{"worker", "one"}
	members := []vivid.ClusterMember{
		{ID: "old", Address: "127.0.0.1:9001", Status: vivid.ClusterMemberStatusUp, Reachability: vivid.ClusterReachabilityUnreachable},
		{ID: "new", Address: "127.0.0.1:9001", Status: vivid.ClusterMemberStatusUp},
		{Address: "127.0.0.1:9002", Status: vivid.ClusterMemberStatusUp},
		{Address: "127.0.0.1:9003", Status: vivid.ClusterMemberStatusJoining},
		{Address: "127.0.0.1:9004", Status: vivid.ClusterMemberStatusLeaving},
		{Address: "127.0.0.1:9005", Status: vivid.ClusterMemberStatusRemoved},
		{Address: "0.0.0.0:9006", Status: vivid.ClusterMemberStatusUp},
	}
	before := slices.Clone(members)
	candidates := virtualCandidates(key, members, "")
	require.Len(t, candidates, 2)
	require.Equal(t, before, members, "不修改或重排共享成员快照")
	slices.Reverse(members)
	require.Equal(t, candidates, virtualCandidates(key, members, ""), "相同成员视图不依赖输入顺序或重复实例")
	var contacted []string
	owner, err := clusterstore.NewVirtualOwner(candidates[1].address)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	selected, err := selectVirtualOwner(ctx, key, members, "", func(ctx context.Context, address, kind string) (clusterstore.VirtualOwner, error) {
		contacted = append(contacted, address)
		require.Equal(t, "worker", kind)
		if address != owner.Address {
			// 当前地址即使返回另一地址的合法身份，也不能作为重定向被采用。
			return owner, nil
		}
		return owner, nil
	})
	require.NoError(t, err)
	require.Equal(t, owner, selected)
	require.Equal(t, []string{candidates[0].address, candidates[1].address}, contacted)
}

func TestVirtualPlacement_IdentityDataCenter(t *testing.T) {
	policy := vivid.VirtualActorRoutingOptions{PreferredDataCenters: map[string]string{"worker": "default"},
		PreferredDataCenter: func(kind, name string) string {
			require.Equal(t, "worker", kind)
			switch name {
			case "alice":
				return "east"
			case "bob":
				return "west"
			case "invalid":
				return "bad dc"
			case "panic":
				panic("policy failure")
			}
			return ""
		}}
	s := &System{options: vivid.NewActorSystemOptions(vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterVirtualActors(policy)))}
	c := &virtualOwnershipClient{control: &raftControlClient{system: s}}
	for name, want := range map[string]string{"alice": "east", "bob": "west", "other": "default"} {
		dc, err := c.preferredDataCenter(virtualKey{"worker", name})
		require.NoError(t, err)
		require.Equal(t, want, dc)
	}
	for _, name := range []string{"invalid", "panic"} {
		_, err := c.preferredDataCenter(virtualKey{"worker", name})
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
}

func TestVirtualPlacement_ShardPrimaryDataCenter(t *testing.T) {
	sharding := &vivid.ClusterShardingOptions{Shards: []vivid.ClusterShardOptions{{PrimaryDataCenter: "east"}, {PrimaryDataCenter: "west"}}}
	keys := make(map[uint32]virtualKey)
	for i := 0; i < 100 && len(keys) != 2; i++ {
		key := virtualKey{"worker", strconv.Itoa(i)}
		keys[logicalShard(2, "actor", key.kind, key.name)] = key
	}
	require.Len(t, keys, 2)
	for index, key := range keys {
		t.Run(sharding.Shards[index].PrimaryDataCenter, func(t *testing.T) {
			o := &vivid.ActorSystemClusterOptions{Sharding: sharding}
			s := &System{options: &vivid.ActorSystemOptions{ClusterOptions: o}}
			c := &virtualOwnershipClient{control: &raftControlClient{system: s}}
			check := func(want string) {
				t.Helper()
				dc, err := c.preferredDataCenter(key)
				require.NoError(t, err)
				require.Equal(t, want, dc)
			}
			check(sharding.Shards[index].PrimaryDataCenter)
			o.VirtualActors = &vivid.VirtualActorRoutingOptions{PreferredDataCenters: map[string]string{"worker": "kind"}}
			check("kind")
			o.VirtualActors.PreferredDataCenter = func(string, string) string { return "business" }
			check("business")
			o.VirtualActors.PreferredDataCenter = func(string, string) string { return "" }
			check("kind")
			delete(o.VirtualActors.PreferredDataCenters, "worker")
			check(sharding.Shards[index].PrimaryDataCenter)
			o.VirtualActors.PreferredDataCenter = func(string, string) string { return "bad dc" }
			_, err := c.preferredDataCenter(key)
			require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
			o.VirtualActors.PreferredDataCenter = func(string, string) string { panic("policy failure") }
			_, err = c.preferredDataCenter(key)
			require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
			o.VirtualActors = nil
			o.Sharding = &vivid.ClusterShardingOptions{Shards: []vivid.ClusterShardOptions{{}, {}}}
			check("")
			o.Sharding = nil
			check("")
		})
	}
}

func TestVirtualPlacement_DataCenterPreferenceAndFallback(t *testing.T) {
	key := virtualKey{"worker", "one"}
	members := []vivid.ClusterMember{{Address: "127.0.0.1:9001", Status: vivid.ClusterMemberStatusUp}, {Address: "127.0.0.1:9002", Status: vivid.ClusterMemberStatusUp}}
	order := virtualCandidates(key, members, "")
	for i := range members {
		if members[i].Address == order[1].address {
			members[i].DataCenter = "east"
		}
	}
	var contacted []string
	selected, err := selectVirtualOwner(context.Background(), key, members, "east", func(_ context.Context, address, _ string) (clusterstore.VirtualOwner, error) {
		contacted = append(contacted, address)
		if address == order[1].address {
			return clusterstore.VirtualOwner{}, errVirtualActivationNotReady
		}
		return clusterstore.NewVirtualOwner(address)
	})
	require.NoError(t, err)
	require.Equal(t, []string{order[1].address, order[0].address}, contacted)
	require.Equal(t, order[0].address, selected.Address)
}

func TestVirtualPlacement_TCPRebalanceAfterPreferredCenterJoins(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	control := publicVirtualSystem(t, address, testCoordinationOption(o))
	waitCoordinationLeader(t, control)
	opts := func(dc string) vivid.ActorSystemOption {
		return vivid.WithActorSystemClusterOptions(
			vivid.WithActorSystemClusterName(o.GroupID), vivid.WithActorSystemClusterDataCenter(dc),
			vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(5*time.Millisecond),
			vivid.WithActorSystemClusterGracefulShutdownTimeout(300*time.Millisecond),
			vivid.WithActorSystemClusterCoordinationMembers(o.Members),
			vivid.WithActorSystemClusterVirtualActors(vivid.VirtualActorRoutingOptions{PreferredDataCenters: map[string]string{"worker": "east"}, RebalanceInterval: 40 * time.Millisecond}))
	}
	provider := vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return new(snapshotWorker) }))
	west := publicVirtualSystem(t, admissionSystemAddress(t), opts("west"), provider)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), opts("west"))
	waitPlacementMembers(t, caller, west.Ref().GetAddress())
	ref := caller.Cluster().VirtualRef("worker", "one")
	first, err := caller.Ask(ref, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, west.Ref().GetAddress(), first.(vivid.ActorRef).GetAddress())
	before, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	saved := make(chan error, 1)
	require.NoError(t, west.Ask(first.(vivid.ActorRef), func(w *snapshotWorker) { saved <- w.save([]byte("west")) }, 2*time.Second).Wait())
	require.NoError(t, <-saved)
	east := publicVirtualSystem(t, admissionSystemAddress(t), opts("east"), provider)
	waitPlacementMembers(t, west, east.Ref().GetAddress())
	require.Eventually(t, func() bool {
		after, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
		return err == nil && after.OwnerAddress == east.Ref().GetAddress() && after.Generation > before.Generation
	}, 5*time.Second, 20*time.Millisecond)
	next, err := caller.Ask(ref, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, east.Ref().GetAddress(), next.(vivid.ActorRef).GetAddress())
	restored := make(chan string, 1)
	require.NoError(t, east.Ask(next.(vivid.ActorRef), func(w *snapshotWorker) { restored <- string(w.data) }, 2*time.Second).Wait())
	require.Equal(t, "west", <-restored)
}

func TestVirtualPlacement_TCPRebalanceContinuesAfterActivationLoss(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	control := publicVirtualSystem(t, address, testCoordinationOption(o))
	waitCoordinationLeader(t, control)
	opts := func(dc string) vivid.ActorSystemOption {
		return vivid.WithActorSystemClusterOptions(
			vivid.WithActorSystemClusterName(o.GroupID), vivid.WithActorSystemClusterDataCenter(dc),
			vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(5*time.Millisecond),
			vivid.WithActorSystemClusterCoordinationMembers(o.Members),
			vivid.WithActorSystemClusterVirtualActors(vivid.VirtualActorRoutingOptions{
				Timeout: time.Second, PreferredDataCenters: map[string]string{"worker": "east"}, RebalanceInterval: 40 * time.Millisecond,
			}))
	}
	var activated atomic.Int32
	provider := vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		activated.Add(1)
		return new(snapshotWorker)
	}))
	west := publicVirtualSystem(t, admissionSystemAddress(t), opts("west"), provider)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), opts("west"))
	waitPlacementMembers(t, caller, west.Ref().GetAddress())
	ref := caller.Cluster().VirtualRef("worker", "one")
	physical, err := caller.Ask(ref, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	saved := make(chan error, 1)
	require.NoError(t, west.Ask(physical.(vivid.ActorRef), func(w *snapshotWorker) { saved <- w.save([]byte("before-move")) }, 2*time.Second).Wait())
	require.NoError(t, <-saved)
	before, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	east := NewSystem(vivid.WithActorSystemRemoting(admissionSystemAddress(t)), vivid.WithActorSystemLogger(&loggerProbe{}), opts("east"), provider)
	var dropped atomic.Bool
	east.remotingEnvelopHandler = &controlEnvelopHandler{NetworkEnvelopHandler: east.remotingEnvelopHandler, hold: func(request probeRequest) bool {
		_, activation := request.message.(*virtual.ActivationRequest)
		return activation && dropped.CompareAndSwap(false, true)
	}}
	require.NoError(t, east.Start())
	t.Cleanup(func() {
		if !east.requestsStopped() {
			require.NoError(t, east.Stop(5*time.Second))
		}
	})
	waitPlacementMembers(t, west, east.Ref().GetAddress())
	// 只查归属，不用业务访问触发激活；后台交接须自行继续。
	require.Eventually(t, func() bool {
		after, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
		return err == nil && after.OwnerAddress == east.Ref().GetAddress() && after.Generation > before.Generation
	}, 5*time.Second, 20*time.Millisecond)
	require.True(t, dropped.Load())
	require.Eventually(t, func() bool { return caller.Ask(ref, caller.Ref(), time.Second).Wait() == nil }, 3*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 2, activated.Load(), "丢失激活不能创建重复业务实例")
	current, err := caller.Ask(ref, caller.Ref(), time.Second).Result()
	require.NoError(t, err)
	restored := make(chan string, 1)
	require.NoError(t, east.Ask(current.(vivid.ActorRef), func(w *snapshotWorker) { restored <- string(w.data) }, time.Second).Wait())
	require.Equal(t, "before-move", <-restored)
}

func TestVirtualPlacement_ReadOnlyTimeoutAndTotalCancellation(t *testing.T) {
	members := []vivid.ClusterMember{
		{Address: "127.0.0.1:9001", Status: vivid.ClusterMemberStatusUp},
		{Address: "127.0.0.1:9002", Status: vivid.ClusterMemberStatusUp},
	}
	key := virtualKey{"worker", "one"}
	order := virtualCandidates(key, members, "")
	owner, err := clusterstore.NewVirtualOwner(order[1].address)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var calls int
	selected, err := selectVirtualOwner(ctx, key, members, "", func(ctx context.Context, address, _ string) (clusterstore.VirtualOwner, error) {
		calls++
		if address == order[0].address {
			<-ctx.Done()
			return clusterstore.VirtualOwner{}, ctx.Err()
		}
		return owner, nil
	})
	require.NoError(t, err)
	require.Equal(t, owner, selected)
	require.Equal(t, 2, calls, "只读发现超时仍给下一候选保留预算")
	cancel()
	_, err = selectVirtualOwner(ctx, key, members, "", func(context.Context, string, string) (clusterstore.VirtualOwner, error) {
		t.Fatal("总预算取消后不得继续发现")
		return owner, nil
	})
	require.ErrorIs(t, err, context.Canceled)
}

type placementTestBackend struct {
	*routerReadyTestBackend
	selectFn func(context.Context, virtualKey) (clusterstore.VirtualOwner, error)
}

func (b *placementTestBackend) selectOwner(ctx context.Context, key virtualKey) (clusterstore.VirtualOwner, error) {
	return b.selectFn(ctx, key)
}

func TestVirtualPlacement_ExistingOwnershipAndUnknownActivationNeverSwitch(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "existing"}[exists], func(t *testing.T) {
			s, router, backend, value := newRouterTest(t, 4, 4)
			var selections, activations int
			backend.lookupFn = func(context.Context, virtualKey) (clusterstore.VirtualOwnership, bool, error) {
				return value, exists, nil
			}
			router.backend = &placementTestBackend{routerReadyTestBackend: &routerReadyTestBackend{routerTestBackend: backend,
				activateFn: func(context.Context, virtualKey, clusterstore.VirtualOwner, uint64) (clusterstore.VirtualOwnership, error) {
					activations++
					return clusterstore.VirtualOwnership{}, errVirtualActivationUnknown
				}}, selectFn: func(context.Context, virtualKey) (clusterstore.VirtualOwner, error) {
				selections++
				return value.Owner, nil
			}}
			_, err := router.route(context.Background(), virtualKey{"worker", "one"}, s.Ref(), "payload")
			require.ErrorIs(t, err, errVirtualActivationUnknown)
			require.Equal(t, 1, activations)
			if exists {
				require.Zero(t, selections, "已有归属不进入自动选址")
			} else {
				require.Equal(t, 1, selections, "未知激活不再次选择其他节点")
			}
		})
	}
}

func TestVirtualPlacement_ExplicitCandidateDoesNotFallBack(t *testing.T) {
	s, router, backend, value := newRouterTest(t, 4, 4)
	backend.lookupFn = func(context.Context, virtualKey) (clusterstore.VirtualOwnership, bool, error) {
		return clusterstore.VirtualOwnership{}, false, nil
	}
	router.placements = map[string]string{"worker": value.Owner.Address}
	router.backend = &placementTestBackend{routerReadyTestBackend: &routerReadyTestBackend{routerTestBackend: backend,
		discoverFn: func(_ context.Context, address, kind string) (clusterstore.VirtualOwner, error) {
			require.Equal(t, value.Owner.Address, address)
			return clusterstore.VirtualOwner{}, errVirtualActivationNotReady
		}}, selectFn: func(context.Context, virtualKey) (clusterstore.VirtualOwner, error) {
		t.Fatal("显式入口不可用时不能绕过调用方限制")
		return value.Owner, nil
	}}
	_, err := router.route(context.Background(), virtualKey{"worker", "one"}, s.Ref(), "payload")
	require.ErrorIs(t, err, errVirtualActivationNotReady)
}

func TestVirtualPlacement_TCPAutomaticActivationAndDrain(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	control := publicVirtualSystem(t, address, testCoordinationOption(o))
	waitCoordinationLeader(t, control)
	var provided atomic.Int32
	provider := vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		provided.Add(1)
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			if _, ok := ctx.Message().(*Ref); ok {
				ctx.Reply(ctx.Ref())
			}
		})
	}))
	options := testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members})
	a := publicVirtualSystem(t, admissionSystemAddress(t), options, provider)
	b := publicVirtualSystem(t, admissionSystemAddress(t), options, provider)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), options)
	waitPlacementMembers(t, caller, address, a.Ref().GetAddress(), b.Ref().GetAddress(), caller.Ref().GetAddress())
	identity := caller.Cluster().VirtualRef("worker", "one")
	physical, err := caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, provided.Load())
	before, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	previous, next := a, b
	if physical.(vivid.ActorRef).GetAddress() == b.Ref().GetAddress() {
		previous, next = b, a
	}
	require.Equal(t, previous.Ref().GetAddress(), before.OwnerAddress)
	require.NoError(t, previous.drainVirtualActors(3*time.Second))
	physical, err = caller.Ask(identity, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err, "同一调用方无须修改候选配置，明确拒绝后的新解析可选择未排空节点")
	require.Equal(t, next.Ref().GetAddress(), physical.(vivid.ActorRef).GetAddress())
	after, err := caller.lookupVirtualActorOwnership("worker", "one").Result()
	require.NoError(t, err)
	require.Greater(t, after.Generation, before.Generation)
	require.EqualValues(t, 2, provided.Load())
	require.NoError(t, next.drainVirtualActors(3*time.Second))
	require.Error(t, caller.Ask(caller.Cluster().VirtualRef("worker", "missing"), caller.Ref(), time.Second).Wait())
	require.EqualValues(t, 2, provided.Load(), "无托管节点时不能降级本地或忽略排空")
}

func TestVirtualPlacement_TCPLateDiscoveryAndUnknownActivation(t *testing.T) {
	for _, scenario := range []string{"close discovery", "stop discovery", "unknown activation"} {
		t.Run(scenario, func(t *testing.T) {
			address := admissionSystemAddress(t)
			o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
			control := publicVirtualSystem(t, address, testCoordinationOption(o))
			waitCoordinationLeader(t, control)
			var provided, business atomic.Int32
			provider := vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
				provided.Add(1)
				return vivid.ActorFN(func(ctx vivid.ActorContext) {
					if _, ok := ctx.Message().(*Ref); ok {
						business.Add(1)
						ctx.Reply(ctx.Ref())
					}
				})
			}))
			options := testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members})
			a := publicVirtualSystem(t, admissionSystemAddress(t), options, provider)
			b := publicVirtualSystem(t, admissionSystemAddress(t), options, provider)
			caller := NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}), vivid.WithActorSystemRemoting(admissionSystemAddress(t)),
				testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members, Timeout: 500 * time.Millisecond}))
			held := make(chan probeRequest, 1)
			var holding atomic.Bool
			var activations atomic.Int32
			holding.Store(true)
			handler := &controlEnvelopHandler{NetworkEnvelopHandler: caller.remotingEnvelopHandler, hold: func(p probeRequest) bool {
				match := false
				if _, ok := p.message.(*virtual.ActivationResult); ok {
					activations.Add(1)
				}
				if scenario == "unknown activation" {
					_, match = p.message.(*virtual.ActivationResult)
				} else if response, ok := p.message.(*virtual.DiscoveryResult); ok {
					match = response.Status == virtual.DiscoveryAvailable
				}
				if match && holding.CompareAndSwap(true, false) {
					held <- p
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
			waitPlacementMembers(t, caller, address, a.Ref().GetAddress(), b.Ref().GetAddress())
			client := caller.virtualCoordinator.cluster.client
			request := caller.Ask(caller.Cluster().VirtualRef("worker", "one"), caller.Ref(), 3*time.Second)
			late := receiveRetryResult(t, held)
			switch scenario {
			case "close discovery":
				request.Close(context.Canceled)
				require.ErrorIs(t, request.Wait(), context.Canceled)
			case "stop discovery":
				require.NoError(t, caller.Stop(3*time.Second))
				require.ErrorIs(t, request.Wait(), vivid.ErrorActorSystemStopped)
			case "unknown activation":
				require.Equal(t, virtual.ActivationReady, late.message.(*virtual.ActivationResult).Status)
				require.ErrorIs(t, request.Wait(), vivid.ErrorVirtualOutcomeUnknown)
			}
			require.Eventually(t, func() bool { return len(caller.virtualCoordinator.cluster.router.slots) == 0 }, 3*time.Second, time.Millisecond)
			if scenario != "stop discovery" {
				require.NoError(t, handler.NetworkEnvelopHandler.HandleRemotingEnvelop(late.system, late.sender, late.receiver, late.message))
			}
			if scenario == "unknown activation" {
				require.EqualValues(t, 1, provided.Load(), "未知激活不能转向第二个节点")
				require.EqualValues(t, 1, activations.Load(), "未知激活不发送第二个激活请求")
				_, exists, err := client.lookup(context.Background(), virtualKey{"worker", "one"})
				require.NoError(t, err)
				require.True(t, exists, "回执丢失时认领和初始化可能已经成功")
			} else {
				require.Zero(t, provided.Load(), "已取消的发现成功回执不能继续初始化")
				require.Zero(t, activations.Load())
			}
			require.Zero(t, business.Load(), "发现取消或未知激活都不能自动发送业务")
		})
	}
}
