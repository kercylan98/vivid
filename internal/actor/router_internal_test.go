package actor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	wire "github.com/kercylan98/vivid/internal/routing"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func routerSystem(t *testing.T, options ...vivid.ActorSystemOption) *System {
	t.Helper()
	s := NewSystem(append([]vivid.ActorSystemOption{vivid.WithActorSystemLogger(log.NewSilentLogger())}, options...)...)
	require.NoError(t, s.Start())
	t.Cleanup(func() {
		err := s.Stop(3 * time.Second)
		if !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
			require.NoError(t, err)
		}
	})
	return s
}
func routerSnapshot(t *testing.T, s *System, ref vivid.ActorRef) *vivid.RouterSnapshot {
	t.Helper()
	value, err := s.Ask(ref, &vivid.RouterSnapshotRequest{}, time.Second).Result()
	require.NoError(t, err)
	return value.(*vivid.RouterSnapshot)
}
func routerWorker() vivid.Actor {
	return vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch ctx.Message().(type) {
		case int, *topicTestMessage:
			ctx.Reply(ctx.Ref())
		case bool:
			ctx.Reply(len(ctx.(*Context).watchers))
		}
	})
}
func routerReply(t *testing.T, s *System, ref vivid.ActorRef) string {
	t.Helper()
	message, err := s.Ask(ref, 1, time.Second).Result()
	require.NoError(t, err)
	return message.(vivid.ActorRef).String()
}
func waitRouterTargets(t *testing.T, s *System, ref vivid.ActorRef, count int) {
	t.Helper()
	require.Eventually(t, func() bool { return len(routerSnapshot(t, s, ref).Routees) == count }, 3*time.Second, 5*time.Millisecond)
}

func TestRouterPoolRoundRobinAndLifecycle(t *testing.T) {
	s := routerSystem(t)
	var created atomic.Int32
	router, err := s.RouterOf(vivid.NewRouterPool(3, vivid.ActorProviderFN(func() vivid.Actor { created.Add(1); return routerWorker() })), vivid.WithActorName("pool"))
	require.NoError(t, err)
	seen := make(map[string]int)
	for range 9 {
		seen[routerReply(t, s, router)]++
	}
	require.Len(t, seen, 3)
	for _, count := range seen {
		require.Equal(t, 3, count)
	}
	stats := routerSnapshot(t, s, router)
	require.EqualValues(t, 9, stats.Routed)
	ref, err := s.ParseRef(stats.Routees[0])
	require.NoError(t, err)
	s.Kill(ref, false)
	require.Eventually(t, func() bool { return created.Load() == 4 && len(routerSnapshot(t, s, router).Routees) == 3 }, time.Second, 5*time.Millisecond)
	for range 6 {
		routerReply(t, s, router)
	}
	s.Kill(router, false)
	require.Eventually(t, func() bool { _, exists := s.actorContexts.Load(router.GetPath()); return !exists }, time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		for _, path := range stats.Routees {
			ref, _ := s.ParseRef(path)
			if _, exists := s.actorContexts.Load(ref.GetPath()); exists {
				return false
			}
		}
		return true
	}, time.Second, 5*time.Millisecond)
	require.EqualValues(t, 4, created.Load(), "shutdown must not replenish workers")
}

func TestRouterGroupUpdateDeathAndSender(t *testing.T) {
	s := routerSystem(t)
	a, err := s.ActorOf(routerWorker())
	require.NoError(t, err)
	b, err := s.ActorOf(routerWorker())
	require.NoError(t, err)
	router, err := s.RouterOf(vivid.NewRouterGroup(vivid.ActorRefs{a, a, b}))
	require.NoError(t, err)
	seen := map[string]bool{routerReply(t, s, router): true, routerReply(t, s, router): true}
	require.Len(t, seen, 2)
	_, err = s.Ask(router, &vivid.RouterSetRoutees{Routees: vivid.ActorRefs{a}}, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, a.String(), routerReply(t, s, router))
	require.True(t, s.HeartbeatProbe(b).Available)
	s.Kill(a, false)
	waitRouterTargets(t, s, router, 0)
	require.ErrorIs(t, s.Ask(router, 1, time.Second).Wait(), vivid.ErrorRouterNoRoutees)
	_, err = s.Ask(router, &vivid.RouterSetRoutees{Routees: vivid.ActorRefs{b}}, time.Second).Result()
	require.NoError(t, err)
	s.Kill(router, false)
	require.Eventually(t, func() bool { _, exists := s.actorContexts.Load(router.GetPath()); return !exists }, time.Second, 5*time.Millisecond)
	require.True(t, s.HeartbeatProbe(b).Available)
}

func TestRouterStrategiesAndInvalidSelection(t *testing.T) {
	s := routerSystem(t)
	var refs vivid.ActorRefs
	for range 4 {
		ref, err := s.ActorOf(routerWorker())
		require.NoError(t, err)
		refs = append(refs, ref)
	}
	for mode, strategy := range []vivid.RouterOption{vivid.WithRouterStrategy(vivid.RouterRandom), vivid.WithRouterConsistentHash(func(vivid.Message) (string, error) { return "same-key", nil })} {
		router, err := s.RouterOf(vivid.NewRouterGroup(refs, strategy))
		require.NoError(t, err)
		seen := make(map[string]bool)
		for range 32 {
			seen[routerReply(t, s, router)] = true
		}
		if mode == 1 {
			require.Len(t, seen, 1)
			require.Equal(t, routerReply(t, s, router), routerReply(t, s, router))
		} else {
			for target := range seen {
				found := false
				for _, ref := range refs {
					found = found || ref.String() == target
				}
				require.True(t, found)
			}
		}
	}
	for _, selector := range []func(vivid.Message, vivid.ActorRefs) (int, error){func(vivid.Message, vivid.ActorRefs) (int, error) { return -1, nil }, func(vivid.Message, vivid.ActorRefs) (int, error) { panic("invalid") }, func(vivid.Message, vivid.ActorRefs) (int, error) { return 0, errors.New("no") }} {
		router, err := s.RouterOf(vivid.NewRouterGroup(refs, vivid.WithRouterSelector(selector)))
		require.NoError(t, err)
		require.ErrorIs(t, s.Ask(router, 1, time.Second).Wait(), vivid.ErrorRouterSelection)
	}
}

func TestServicesCancellationAndFailedRestart(t *testing.T) {
	s := NewSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()))
	_, err := s.Services().Lookup(context.Background(), "compute")
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, s.Start())
	defer func() { _ = s.Stop(time.Second) }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.Services().Lookup(ctx, "compute")
	require.ErrorIs(t, err, context.Canceled)
	ref, err := s.ActorOf(routerWorker(), vivid.WithActorService("compute"), vivid.WithActorProvider(vivid.ActorProviderFN(func() vivid.Actor { return nil })))
	require.NoError(t, err)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "expected failed provider"})
	require.Eventually(t, func() bool { return ref.(*Ref).events.closed.Load() }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		listing, e := s.Services().Lookup(context.Background(), "compute")
		return e == nil && len(listing.Endpoints) == 0
	}, time.Second, time.Millisecond)
	_, err = s.Services().Register("new", ref)
	require.ErrorIs(t, err, vivid.ErrorActorDeaded)
	require.NoError(t, s.Stop(time.Second))
	_, err = s.Services().Lookup(context.Background(), "compute")
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
}

func TestServicesGossipIncarnationAndStopCancellation(t *testing.T) {
	s := topicTestSystem(t, "service-incarnation")
	ref, err := s.ActorOf(routerWorker(), vivid.WithActorService("compute"))
	require.NoError(t, err)
	before, err := s.Services().Lookup(context.Background(), "compute")
	require.NoError(t, err)
	require.Len(t, before.Endpoints, 1)
	s.AdvancedTell(true, s.gossipRef, &RestartMessage{Reason: "service incarnation"})
	require.Eventually(t, func() bool {
		snapshot, err := s.clusterSnapshot(time.Second).Result()
		return err == nil && snapshot.LocalID() != before.Endpoints[0].NodeID
	}, time.Second, time.Millisecond)
	entry := before.Endpoints[0]
	ingress, _ := NewRef(s.Ref().GetAddress(), wire.Path)
	require.ErrorIs(t, s.Ask(ingress, &wire.Delivery{Cluster: "service-incarnation", Instance: entry.NodeID, Service: "compute", Registration: entry.ID, Message: 1}, time.Second).Wait(), vivid.ErrorServiceStale)
	after, err := s.Services().Lookup(context.Background(), "compute")
	require.NoError(t, err)
	require.Len(t, after.Endpoints, 1)
	require.Equal(t, ref.String(), after.Endpoints[0].Ref.String())
	require.Equal(t, entry.ID, after.Endpoints[0].ID)
	require.NotEqual(t, entry.NodeID, after.Endpoints[0].NodeID)
	joining := routerSystem(t, vivid.WithActorSystemRemoting(admissionSystemAddress(t)), vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("service-joining"), vivid.WithActorSystemClusterLaunchDelay(time.Hour), vivid.WithActorSystemClusterGracefulShutdownTimeout(20*time.Millisecond)))
	joining.services.slots = make(chan struct{}, 1)
	result := make(chan error, 1)
	go func() { _, err := joining.Services().Lookup(context.Background(), "compute"); result <- err }()
	require.Eventually(t, func() bool { return len(joining.services.slots) == 1 }, time.Second, time.Millisecond)
	_, err = joining.Services().Lookup(context.Background(), "compute")
	require.ErrorIs(t, err, vivid.ErrorServiceOverloaded)
	require.NoError(t, joining.Stop(time.Second))
	require.ErrorIs(t, receiveRetryResult(t, result), context.Canceled)
	require.Zero(t, len(joining.services.slots))
}

func TestRouterBroadcastAskAndBackpressure(t *testing.T) {
	s := routerSystem(t)
	messages := make(chan int, 8)
	a, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if m, ok := ctx.Message().(int); ok {
			messages <- m
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	b, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if m, ok := ctx.Message().(int); ok {
			messages <- m
		}
	}))
	require.NoError(t, err)
	router, err := s.RouterOf(vivid.NewRouterGroup(vivid.ActorRefs{a, b}))
	require.NoError(t, err)
	require.ErrorIs(t, s.Ask(router, &vivid.RouterBroadcast{Message: 1}, time.Second).Wait(), vivid.ErrorRouterBroadcastAsk)
	s.Tell(router, &vivid.RouterBroadcast{Message: 2})
	require.Equal(t, 2, receiveRetryResult(t, messages))
	require.Equal(t, 2, receiveRetryResult(t, messages))
	_, err = s.Ask(router, &vivid.RouterSetRoutees{Routees: vivid.ActorRefs{a}}, time.Second).Result()
	require.NoError(t, err)
	value, _ := s.actorContexts.Load(a.GetPath())
	owner := value.(*Context)
	owner.mailbox.Pause()
	defer owner.mailbox.Resume()
	first := s.Ask(router, 3, 100*time.Millisecond)
	require.Eventually(t, func() bool { return routerSnapshot(t, s, router).Routed >= 3 }, time.Second, time.Millisecond)
	require.ErrorIs(t, s.Ask(router, 4, time.Second).Wait(), vivid.ErrorMailboxOverloaded)
	require.ErrorIs(t, first.Wait(), vivid.ErrorFutureTimeout)
	owner.mailbox.Resume()
	require.Equal(t, 3, receiveRetryResult(t, messages))
	stats := routerSnapshot(t, s, router)
	require.EqualValues(t, 1, stats.Broadcasts)
	require.EqualValues(t, 1, stats.Rejected)
}

func TestServicesLocalLifetimeAndStaleDelivery(t *testing.T) {
	s := routerSystem(t)
	ref, err := s.ActorOf(routerWorker(), vivid.WithActorName("service-worker"), vivid.WithActorService("compute"))
	require.NoError(t, err)
	listing, err := s.Services().Lookup(context.Background(), "compute")
	require.NoError(t, err)
	require.True(t, listing.Complete)
	require.Len(t, listing.Endpoints, 1)
	endpoint := listing.Endpoints[0]
	parsed, err := s.ParseRef(ref.String())
	require.NoError(t, err)
	_, err = s.Services().Register("bad", parsed)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	handle, err := s.Services().Register("extra", ref)
	require.NoError(t, err)
	handle.Close()
	handle.Close()
	listing, err = s.Services().Lookup(context.Background(), "extra")
	require.NoError(t, err)
	require.Empty(t, listing.Endpoints)
	s.Kill(ref, false)
	require.Eventually(t, func() bool { _, exists := s.actorContexts.Load(ref.GetPath()); return !exists }, time.Second, time.Millisecond)
	newRef, err := s.ActorOf(routerWorker(), vivid.WithActorName("service-worker"), vivid.WithActorService("compute"))
	require.NoError(t, err)
	ingress, _ := NewRef(newRef.GetAddress(), wire.Path)
	require.ErrorIs(t, s.Ask(ingress, &wire.Delivery{Instance: endpoint.NodeID, Service: "compute", Registration: endpoint.ID, Message: 1}, time.Second).Wait(), vivid.ErrorServiceStale)
	listing, err = s.Services().Lookup(context.Background(), "compute")
	require.NoError(t, err)
	require.Len(t, listing.Endpoints, 1)
	require.NotEqual(t, endpoint.ID, listing.Endpoints[0].ID)
	bad, err := s.ActorOf(routerWorker(), vivid.WithActorService("valid", ""))
	require.Error(t, err)
	require.Nil(t, bad)
	listing, err = s.Services().Lookup(context.Background(), "valid")
	require.NoError(t, err)
	require.Empty(t, listing.Endpoints)
}

func TestServiceRouterLocalRefreshAndTTL(t *testing.T) {
	s := routerSystem(t)
	router, err := s.RouterOf(vivid.NewServiceRouter("compute", vivid.WithRouterDiscovery(15*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond)))
	require.NoError(t, err)
	require.ErrorIs(t, s.Ask(router, 1, time.Second).Wait(), vivid.ErrorRouterNoRoutees)
	ref, err := s.ActorOf(routerWorker(), vivid.WithActorService("compute"))
	require.NoError(t, err)
	waitRouterTargets(t, s, router, 1)
	require.Equal(t, ref.String(), routerReply(t, s, router))
	handle, err := s.Services().Register("other", ref)
	require.NoError(t, err)
	handle.Close()
	s.Kill(ref, false)
	waitRouterTargets(t, s, router, 0)
	require.ErrorIs(t, s.Ask(router, 1, time.Second).Wait(), vivid.ErrorRouterNoRoutees)
}

func TestRouterAndServiceTCP(t *testing.T) {
	a := topicTestSystem(t, "router-tcp")
	b := topicTestSystem(t, "router-tcp", a.Ref().GetAddress())
	topicTestView(t, a, 2)
	topicTestView(t, b, 2)
	worker, err := b.ActorOf(routerWorker(), vivid.WithActorService("compute"))
	require.NoError(t, err)
	listing, err := a.Services().Lookup(context.Background(), "compute")
	require.NoError(t, err)
	require.Len(t, listing.Endpoints, 1)
	router, err := a.RouterOf(vivid.NewServiceRouter("compute", vivid.WithRouterDiscovery(30*time.Millisecond, 300*time.Millisecond, time.Second)))
	require.NoError(t, err)
	waitRouterTargets(t, a, router, 1)
	value, err := a.Ask(router, &topicTestMessage{Value: 1}, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, worker.String(), value.(vivid.ActorRef).String())
	// 路由入口也可以在远端，Worker 仍直接回复原调用者的 Future。
	remote, _ := NewRef(a.Ref().GetAddress(), router.GetPath())
	value, err = b.Ask(remote, &topicTestMessage{Value: 2}, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, worker.String(), value.(vivid.ActorRef).String())
	value, err = b.Ask(remote, &vivid.RouterSnapshotRequest{}, time.Second).Result()
	require.NoError(t, err)
	require.Len(t, value.(*vivid.RouterSnapshot).Routees, 1)
	require.ErrorIs(t, b.Ask(remote, &vivid.RouterBroadcast{Message: &topicTestMessage{Value: 3}}, time.Second).Wait(), vivid.ErrorRouterBroadcastAsk)
	explicit, err := a.RouterOf(vivid.NewRouterGroup(vivid.ActorRefs{worker}))
	require.NoError(t, err)
	_, err = a.Ask(explicit, &vivid.RouterSnapshotRequest{}, time.Second).Result()
	require.NoError(t, err)
	// 确认远端已处理 Watch 后才触发死亡；否则普通 Watch 不提供历史终止回放。
	require.Eventually(t, func() bool {
		value, err := b.Ask(worker, true, time.Second).Result()
		return err == nil && value.(int) >= 1
	}, time.Second, time.Millisecond)
	b.Kill(worker, false)
	waitRouterTargets(t, a, explicit, 0)
}

func TestRouterMailboxAdmissionAndBlockedInspection(t *testing.T) {
	o, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	defer o.Close(context.Background())
	s := routerSystem(t, vivid.WithActorSystemObserver(o))
	worker, err := s.ActorOf(routerWorker())
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var calls atomic.Int32
	router, err := s.RouterOf(vivid.NewRouterGroup(vivid.ActorRefs{worker}, vivid.WithRouterSelector(func(vivid.Message, vivid.ActorRefs) (int, error) {
		calls.Add(1)
		close(entered)
		<-release
		return 0, nil
	})), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	first := s.Ask(router, 1, time.Second)
	receiveRetryResult(t, entered)
	require.ErrorIs(t, s.Ask(router, 2, time.Second).Wait(), vivid.ErrorMailboxOverloaded)
	// 查询读取内核已发布值，不向被阻塞的 Router 发消息。
	snapshot, availability := o.InspectActor(router.GetPath())
	require.Equal(t, observability.Available, availability)
	require.True(t, snapshot.RouterKnown)
	require.Equal(t, 1, snapshot.Router.Targets)
	require.EqualValues(t, 1, calls.Load())
	unblock()
	require.NoError(t, first.Wait())
}

func TestRouterDoesNotRetryUnknownBusiness(t *testing.T) {
	s := routerSystem(t)
	processed := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	first, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			processed <- struct{}{}
			<-release
			ctx.Reply(true)
		}
	}))
	require.NoError(t, err)
	var other atomic.Int32
	second, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			other.Add(1)
			ctx.Reply(true)
		}
	}))
	require.NoError(t, err)
	router, err := s.RouterOf(vivid.NewRouterGroup(vivid.ActorRefs{first, second}))
	require.NoError(t, err)
	request := s.Ask(router, 1, 20*time.Millisecond)
	receiveRetryResult(t, processed)
	require.ErrorIs(t, request.Wait(), vivid.ErrorFutureTimeout)
	require.Zero(t, other.Load())
	unblock()
	require.NoError(t, s.Ask(router, 2, time.Second).Wait())
	require.EqualValues(t, 1, other.Load())
}

func TestRouterRegistrationConcurrencyAndObservation(t *testing.T) {
	o, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	defer o.Close(context.Background())
	s := routerSystem(t, vivid.WithActorSystemObserver(o))
	worker, err := s.ActorOf(routerWorker())
	require.NoError(t, err)
	var handles sync.Map
	var waits sync.WaitGroup
	for range 12 {
		waits.Go(func() {
			handle, err := s.Services().Register("same", worker)
			if err == nil {
				handles.Store(handle, true)
			} else {
				require.ErrorIs(t, err, vivid.ErrorServiceAlreadyRegistered)
			}
		})
	}
	waits.Wait()
	listing, err := s.Services().Lookup(context.Background(), "same")
	require.NoError(t, err)
	require.Len(t, listing.Endpoints, 1)
	router, err := s.RouterOf(vivid.NewRouterGroup(vivid.ActorRefs{worker}))
	require.NoError(t, err)
	routerReply(t, s, router)
	var routerMetric, serviceMetric bool
	for _, m := range o.SnapshotSystem().Metrics {
		routerMetric = routerMetric || m.Kind == observability.KindRouter
		serviceMetric = serviceMetric || m.Kind == observability.KindService
	}
	require.True(t, routerMetric)
	require.True(t, serviceMetric)
	require.Eventually(t, func() bool {
		snapshot, _ := o.InspectActor(router.GetPath())
		return snapshot.RouterKnown && snapshot.Router.Targets == 1 && snapshot.Router.Routed == 1
	}, time.Second, time.Millisecond)
	handles.Range(func(key, value any) bool { key.(vivid.ServiceRegistration).Close(); return true })
}

func TestRouterPoolRestartAndFactoryFailure(t *testing.T) {
	s := routerSystem(t)
	var created atomic.Int32
	pool, err := s.RouterOf(vivid.NewRouterPool(1, vivid.ActorProviderFN(func() vivid.Actor { created.Add(1); return routerWorker() })))
	require.NoError(t, err)
	before := routerReply(t, s, pool)
	ref, _ := s.ParseRef(before)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "verify worker restart"})
	require.Eventually(t, func() bool { return created.Load() == 2 && s.HeartbeatProbe(ref).Available }, time.Second, time.Millisecond)
	require.Equal(t, before, routerReply(t, s, pool))
	require.Len(t, routerSnapshot(t, s, pool).Routees, 1)
	for _, provider := range []vivid.ActorProvider{vivid.ActorProviderFN(func() vivid.Actor { return nil }), vivid.ActorProviderFN(func() vivid.Actor { panic("factory failed") })} {
		broken, err := s.RouterOf(vivid.NewRouterPool(1, provider))
		require.NoError(t, err)
		require.ErrorIs(t, s.Ask(broken, 1, time.Second).Wait(), vivid.ErrorActorSpawnFailed)
		require.True(t, routerSnapshot(t, s, broken).WorkerFailed)
	}
}

func TestServicesPreserveRestartAndRejectOldRegistration(t *testing.T) {
	s := routerSystem(t)
	restarted := make(chan struct{}, 1)
	worker := vivid.NewRestartedActor(func(vivid.RestartContext) error { restarted <- struct{}{}; return nil }, routerWorker())
	ref, err := s.ActorOf(worker, vivid.WithActorService("compute"))
	require.NoError(t, err)
	before, err := s.Services().Lookup(context.Background(), "compute")
	require.NoError(t, err)
	require.Len(t, before.Endpoints, 1)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "service restart"})
	receiveRetryResult(t, restarted)
	// 框架恢复普通请求后，登记仍绑定原实例生命周期。
	require.Eventually(t, func() bool { return s.HeartbeatProbe(ref).Available }, time.Second, time.Millisecond)
	after, err := s.Services().Lookup(context.Background(), "compute")
	require.NoError(t, err)
	require.Len(t, after.Endpoints, 1)
	require.Equal(t, before.Endpoints[0].ID, after.Endpoints[0].ID)
	handle, err := s.Services().Register("ephemeral", ref)
	require.NoError(t, err)
	list, err := s.Services().Lookup(context.Background(), "ephemeral")
	require.NoError(t, err)
	require.Len(t, list.Endpoints, 1)
	handle.Close()
	ingress, _ := NewRef(s.Ref().GetAddress(), wire.Path)
	require.ErrorIs(t, s.Ask(ingress, &wire.Delivery{Instance: list.Endpoints[0].NodeID, Service: "ephemeral", Registration: list.Endpoints[0].ID, Message: 1}, time.Second).Wait(), vivid.ErrorServiceStale)
}

func TestRouterConsistentHashSequentialKeys(t *testing.T) {
	for _, base := range []int{1, 100, 1009, 10099} {
		t.Run(fmt.Sprint(base), func(t *testing.T) {
			router := &routerActor{config: vivid.NewRouterGroup(nil, vivid.WithRouterConsistentHash(func(message vivid.Message) (string, error) { return fmt.Sprint(message), nil }))}
			for i := range 3 {
				ref, err := NewRef(LocalAddress, fmt.Sprintf("/@worker-%d", base+i))
				require.NoError(t, err)
				router.targets = append(router.targets, routerTarget{ref: ref})
			}
			var selected [3]int
			owners := make([]string, 1000)
			for key := range 1000 {
				index, err := router.selectTarget(key)
				require.NoError(t, err)
				selected[index]++
				owners[key] = router.targets[index].ref.String()
			}
			for _, count := range selected {
				require.Greater(t, count, 100, "连续业务键不能因目标名称的相邻后缀集中到单个 Worker: %v", selected)
			}
			router.targets[0], router.targets[2] = router.targets[2], router.targets[0]
			for key, owner := range owners {
				index, err := router.selectTarget(key)
				require.NoError(t, err)
				require.Equal(t, owner, router.targets[index].ref.String(), "目标顺序不能改变同一业务键的选择")
			}
		})
	}
}

func TestRouterConsistentHashRemovalAndSelectorIsolation(t *testing.T) {
	s := routerSystem(t)
	var refs vivid.ActorRefs
	for range 3 {
		ref, err := s.ActorOf(routerWorker())
		require.NoError(t, err)
		refs = append(refs, ref)
	}
	router, err := s.RouterOf(vivid.NewRouterGroup(refs, vivid.WithRouterConsistentHash(func(message vivid.Message) (string, error) { return fmt.Sprint(message), nil })))
	require.NoError(t, err)
	original := make(map[int]string)
	for key := range 100 {
		reply, err := s.Ask(router, key, time.Second).Result()
		require.NoError(t, err)
		original[key] = reply.(vivid.ActorRef).String()
	}
	_, err = s.Ask(router, &vivid.RouterSetRoutees{Routees: refs[:2]}, time.Second).Result()
	require.NoError(t, err)
	var unchanged, moved int
	for key, owner := range original {
		reply, err := s.Ask(router, key, time.Second).Result()
		require.NoError(t, err)
		actual := reply.(vivid.ActorRef).String()
		if owner != refs[2].String() {
			require.Equal(t, owner, actual)
			unchanged++
		} else {
			require.NotEqual(t, owner, actual)
			moved++
		}
	}
	require.Positive(t, unchanged)
	require.Positive(t, moved)
	custom, err := s.RouterOf(vivid.NewRouterGroup(refs, vivid.WithRouterSelector(func(_ vivid.Message, copy vivid.ActorRefs) (int, error) { copy[0] = nil; return 0, nil })))
	require.NoError(t, err)
	require.Equal(t, refs[0].String(), routerReply(t, s, custom))
	require.Equal(t, refs[0].String(), routerReply(t, s, custom))
}

func TestServiceRouterExpiresListingWithoutRefresh(t *testing.T) {
	s := routerSystem(t)
	_, err := s.ActorOf(routerWorker(), vivid.WithActorService("compute"))
	require.NoError(t, err)
	router, err := s.RouterOf(vivid.NewServiceRouter("compute", vivid.WithRouterDiscovery(100*time.Millisecond, 20*time.Millisecond, 130*time.Millisecond)))
	require.NoError(t, err)
	waitRouterTargets(t, s, router, 1)
	value, _ := s.actorContexts.Load(router.GetPath())
	value.(*Context).scheduler.Load().Clear()
	// 超过原列表有效期后，不能将过去观察当成当前可用目标。
	time.Sleep(150 * time.Millisecond)
	require.ErrorIs(t, s.Ask(router, 1, time.Second).Wait(), vivid.ErrorRouterNoRoutees)
}

func TestServiceRouterTCPPartitionPartialDiscoveryAndRecovery(t *testing.T) {
	network := &raftRuntimeNetwork{addresses: make(map[string]uint64), isolated: make(map[uint64]bool), links: make(map[*raftRuntimeLink]bool)}
	t.Cleanup(func() {
		network.mu.Lock()
		network.closed = true
		for _, listener := range network.listeners {
			_ = listener.Close()
		}
		for link := range network.links {
			link.close()
		}
		network.mu.Unlock()
		network.wg.Wait()
	})
	start := func(id uint64, seeds ...string) *System {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		backend := admissionSystemAddress(t)
		network.mu.Lock()
		network.addresses[listener.Addr().String()] = id
		network.listeners = append(network.listeners, listener)
		network.mu.Unlock()
		network.wg.Add(1)
		go network.proxy(listener, backend, id)
		s := routerSystem(t, vivid.WithActorSystemRemoting(backend, listener.Addr().String()), vivid.WithActorSystemRemotingOption(vivid.WithActorSystemRemotingReconnect(0, 10*time.Millisecond, 10*time.Millisecond, 1, false)), vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("router-partition"), vivid.WithActorSystemClusterSeeds(seeds...), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(20*time.Millisecond), vivid.WithActorSystemClusterGracefulShutdownTimeout(50*time.Millisecond)), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(reg vivid.MessageRegistry) { reg.RegisterMessage("topic-test", new(topicTestMessage)) })))
		require.NoError(t, s.clusterReady(time.Second).Wait())
		return s
	}
	a := start(1)
	b := start(2, a.Ref().GetAddress())
	topicTestView(t, a, 2)
	topicTestView(t, b, 2)
	_, err := a.ActorOf(routerWorker(), vivid.WithActorService("compute"))
	require.NoError(t, err)
	remote, err := b.ActorOf(routerWorker(), vivid.WithActorService("compute"))
	require.NoError(t, err)
	router, err := a.RouterOf(vivid.NewServiceRouter("compute", vivid.WithRouterDiscovery(20*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond)))
	require.NoError(t, err)
	waitRouterTargets(t, a, router, 2)
	network.partition(2)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	listing, err := a.Services().Lookup(ctx, "compute")
	cancel()
	require.ErrorIs(t, err, vivid.ErrorServiceIncomplete)
	require.False(t, listing.Complete)
	require.Len(t, listing.Endpoints, 1)
	require.Equal(t, a.Ref().GetAddress(), listing.Endpoints[0].Ref.GetAddress())
	waitRouterTargets(t, a, router, 1)
	value, err := a.Ask(router, &topicTestMessage{Value: 1}, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, a.Ref().GetAddress(), value.(vivid.ActorRef).GetAddress())
	network.partition()
	waitRouterTargets(t, a, router, 2)
	seen := make(map[string]bool)
	for range 4 {
		value, err = a.Ask(router, &topicTestMessage{Value: 2}, time.Second).Result()
		require.NoError(t, err)
		seen[value.(vivid.ActorRef).String()] = true
	}
	require.True(t, seen[remote.String()])
}

func TestRouterWireRejectsOversizedAndRoundTrip(t *testing.T) {
	s := routerSystem(t)
	for _, message := range []vivid.Message{&vivid.RouterBroadcast{Message: &vivid.RouterSnapshotRequest{}}, &vivid.RouterSetRoutees{Routees: vivid.ActorRefs{s.Ref()}}, &wire.Delivery{Service: "compute", Message: &vivid.RouterSnapshotRequest{}}} {
		writer := serialization.GetWriter()
		require.NoError(t, s.codec.Encode(writer, message))
		data := writer.Bytes()
		serialization.PutWriter(writer)
		reader := serialization.GetReader(data, s.codec.DecodeLimits())
		decoded, err := s.codec.Decode(reader)
		serialization.PutReader(reader)
		require.NoError(t, err)
		require.IsType(t, message, decoded)
	}
	router, err := s.RouterOf(vivid.NewRouterGroup(vivid.ActorRefs{}))
	require.NoError(t, err)
	require.ErrorIs(t, s.Ask(router, 1, time.Second).Wait(), vivid.ErrorRouterNoRoutees)
	for _, config := range []vivid.RouterConfig{vivid.NewRouterPool(0, nil), vivid.NewRouterGroup(vivid.ActorRefs{s.Ref()}), vivid.NewServiceRouter("x", vivid.WithRouterDiscovery(time.Second, time.Second, time.Millisecond)), vivid.NewRouterGroup(nil, vivid.WithRouterConsistentHash(nil))} {
		_, err := s.RouterOf(config)
		require.Error(t, err)
	}
}
