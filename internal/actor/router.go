package actor

import (
	"context"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	wire "github.com/kercylan98/vivid/internal/routing"
	"github.com/kercylan98/vivid/pkg/observability"
)

type routerTarget struct {
	ref      *Ref
	endpoint *vivid.ServiceEndpoint
}
type routerRefresh struct{ owner *routerActor }
type routerListing struct {
	listing vivid.ServiceListing
	err     error
}
type routerActor struct {
	config     vivid.RouterConfig
	targets    []routerTarget
	next       uint64
	stopping   bool
	refreshing bool
	failed     error
	stats      vivid.RouterSnapshot
}

func validateRouter(c vivid.RouterConfig) error {
	modes := 0
	if c.PoolSize != 0 || c.Provider != nil {
		modes++
	}
	if c.Routees != nil {
		modes++
	}
	if c.Service != "" {
		modes++
	}
	if modes != 1 || c.Strategy > vivid.RouterConsistentHash || c.Strategy == vivid.RouterConsistentHash && c.HashKey == nil {
		return vivid.ErrorIllegalArgument
	}
	if c.Provider != nil || c.PoolSize != 0 {
		if c.PoolSize < 1 || c.PoolSize > 4096 || nilRouterValue(c.Provider) {
			return vivid.ErrorIllegalArgument
		}
	}
	if c.Service != "" && (!validServiceName(c.Service) || c.RefreshInterval <= 0 || c.DiscoveryTimeout <= 0 || c.ListingTTL <= 0 || c.RefreshInterval > time.Hour || c.DiscoveryTimeout > 5*time.Second || c.ListingTTL < c.RefreshInterval || c.DiscoveryTimeout > c.ListingTTL-c.RefreshInterval) {
		return vivid.ErrorIllegalArgument
	}
	_, err := routerTargets(c.Routees, nil)
	return err
}
func nilRouterValue(v any) bool {
	if v == nil {
		return true
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Pointer, reflect.Func, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan:
		return value.IsNil()
	}
	return false
}
func routerTargets(refs vivid.ActorRefs, self vivid.ActorRef) ([]routerTarget, error) {
	if len(refs) > wire.MaxEndpoints {
		return nil, vivid.ErrorServiceOverloaded
	}
	targets := make([]routerTarget, 0, len(refs))
	seen := make(map[string]bool)
	for _, reference := range refs {
		ref, ok := reference.(*Ref)
		if !ok || ref == nil || ref.path == "/" || strings.HasPrefix(ref.path, "/@") || len(ref.String()) > 4096 || self != nil && ref.Equals(self) {
			return nil, vivid.ErrorIllegalArgument
		}
		if seen[ref.String()] {
			continue
		}
		seen[ref.String()] = true
		targets = append(targets, routerTarget{ref: ref})
	}
	return targets, nil
}
func (s *System) RouterOf(config vivid.RouterConfig, options ...vivid.ActorOption) (vivid.ActorRef, error) {
	ctx, err := s.beginActorCreation()
	if err != nil {
		return nil, err
	}
	defer s.actorCreations.Done()
	return ctx.RouterOf(config, options...)
}
func (c *Context) RouterOf(config vivid.RouterConfig, options ...vivid.ActorOption) (vivid.ActorRef, error) {
	if err := validateRouter(config); err != nil {
		return nil, err
	}
	config.Routees = append(config.Routees[:0:0], config.Routees...)
	config.WorkerOptions = append([]vivid.ActorOption(nil), config.WorkerOptions...)
	actor := &routerActor{config: config}
	// 路由不改变现有普通 Actor 的邮箱或消息发送热路径。
	options = append([]vivid.ActorOption{vivid.WithActorMailboxCapacity(1024)}, options...)
	return c.actorOf(actor, nil, options...)
}
func (r *routerActor) OnPrelaunch(ctx vivid.PrelaunchContext) error {
	if err := validateRouter(r.config); err != nil {
		return err
	}
	c := ctx.(*Context)
	if _, err := routerTargets(r.config.Routees, c.ref); err != nil {
		return err
	}
	if c.options.Mailbox != nil && !supportsAsyncMailbox(c.options.Mailbox) {
		return vivid.ErrorIllegalArgument
	}
	return nil
}
func (r *routerActor) OnReceive(ctx vivid.ActorContext) {
	c := ctx.(*Context)
	defer r.publish(c)
	switch message := ctx.Message().(type) {
	case *vivid.OnLaunch:
		r.stopping = false
		r.refreshing = false
		r.failed = nil
		r.targets = nil
		r.next = 0
		if r.config.PoolSize > 0 {
			for i := 0; i < r.config.PoolSize; i++ {
				if err := r.spawn(c, i); err != nil {
					r.failed = err
					break
				}
			}
		} else if r.config.Service != "" {
			r.refresh(c)
		} else {
			r.setRoutees(c, r.config.Routees)
		}
		return
	case *vivid.OnKill:
		r.stopping = true
		return
	case *vivid.OnKilled:
		if message.Ref.Equals(ctx.Ref()) {
			return
		}
		for i, target := range r.targets {
			if sameRouterTarget(target.ref, message.Ref) {
				r.targets = append(r.targets[:i], r.targets[i+1:]...)
				if r.config.PoolSize == 0 && r.config.Service == "" {
					r.config.Routees = make(vivid.ActorRefs, len(r.targets))
					for index, remaining := range r.targets {
						r.config.Routees[index] = remaining.ref
					}
				}
				if r.config.PoolSize > 0 && !r.stopping {
					var slot int
					if _, err := fmt.Sscanf(target.ref.path[strings.LastIndexByte(target.ref.path, '/')+1:], "worker-%d", &slot); err == nil {
						if err = r.spawn(c, slot); err != nil {
							r.failed = err
						}
					}
				}
				break
			}
		}
		return
	case *routerRefresh:
		if message.owner == r && !r.stopping {
			r.refresh(c)
		}
		return
	case *vivid.RouterSnapshotRequest:
		stats := r.stats
		stats.WorkerFailed = r.failed != nil
		stats.Routees = make([]string, len(r.targets))
		for i, target := range r.targets {
			stats.Routees[i] = target.ref.String()
		}
		ctx.Reply(&stats)
		return
	case *vivid.RouterSetRoutees:
		if message == nil || r.config.Service != "" || r.config.PoolSize > 0 {
			r.reject(c, vivid.ErrorIllegalArgument)
			return
		}
		if err := r.setRoutees(c, message.Routees); err != nil {
			r.reject(c, err)
			return
		}
		stats := r.stats
		stats.Routees = make([]string, len(r.targets))
		for i, target := range r.targets {
			stats.Routees[i] = target.ref.String()
		}
		ctx.Reply(&stats)
		return
	}
	if r.stopping {
		r.reject(c, vivid.ErrorActorDeaded)
		return
	}
	r.stats.Received++
	if r.failed != nil {
		r.reject(c, r.failed)
		return
	}
	if r.config.Service != "" && (r.stats.DiscoveryAt.IsZero() || time.Since(r.stats.DiscoveryAt) > r.config.ListingTTL) {
		r.reject(c, vivid.ErrorRouterNoRoutees)
		return
	}
	if len(r.targets) == 0 {
		r.reject(c, vivid.ErrorRouterNoRoutees)
		return
	}
	message := ctx.Message()
	if broadcast, ok := message.(*vivid.RouterBroadcast); ok {
		if broadcast == nil || isRequestSender(ctx.Sender()) {
			r.reject(c, vivid.ErrorRouterBroadcastAsk)
			return
		}
		if !validRouterMessage(broadcast.Message) {
			r.reject(c, vivid.ErrorIllegalArgument)
			return
		}
		r.stats.Broadcasts++
		for _, target := range r.targets {
			r.forward(c, target, broadcast.Message)
		}
		return
	}
	if !validRouterMessage(message) {
		r.reject(c, vivid.ErrorIllegalArgument)
		return
	}
	index, err := r.selectTarget(message)
	if err != nil {
		r.reject(c, err)
		return
	}
	r.forward(c, r.targets[index], message)
}
func validRouterMessage(m vivid.Message) bool {
	if nilRouterValue(m) {
		return false
	}
	switch m.(type) {
	case *vivid.RouterBroadcast, *vivid.RouterSetRoutees, *vivid.RouterSnapshotRequest, *vivid.OnLaunch, *vivid.OnKill, *vivid.OnKilled, *wire.Delivery, *wire.Query, *wire.Listing:
		return false
	}
	return true
}

func sameRouterTarget(left *Ref, right vivid.ActorRef) bool {
	r, ok := right.(*Ref)
	if !ok || r == nil {
		return false
	}
	if left.events != nil && r.events != nil {
		return left.events == r.events
	}
	// 网络 Watch 沿用普通远程引用的地址/路径语义；服务 Group 另以注册 ID 隔离实例。
	return left.Equals(right)
}
func (r *routerActor) spawn(c *Context, slot int) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if cause, ok := p.(error); ok {
				err = vivid.ErrorActorSpawnFailed.With(cause)
			} else {
				err = vivid.ErrorActorSpawnFailed.WithMessage("router worker provider panicked")
			}
		}
	}()
	worker := r.config.Provider.Provide()
	if nilRouterValue(worker) {
		return vivid.ErrorActorSpawnFailed.WithMessage("router worker provider returned nil")
	}
	options := append([]vivid.ActorOption{vivid.WithActorMailboxCapacity(1024)}, r.config.WorkerOptions...)
	options = append(options, vivid.WithActorName(fmt.Sprintf("worker-%d", slot)), vivid.WithActorProvider(r.config.Provider))
	ref, err := c.ActorOf(worker, options...)
	if err != nil {
		return err
	}
	r.targets = append(r.targets, routerTarget{ref: ref.(*Ref)})
	slices.SortFunc(r.targets, func(a, b routerTarget) int { return strings.Compare(a.ref.path, b.ref.path) })
	return nil
}
func (r *routerActor) setRoutees(c *Context, refs vivid.ActorRefs) error {
	targets, err := routerTargets(refs, c.ref)
	if err != nil {
		return err
	}
	for _, target := range r.targets {
		c.Unwatch(target.ref)
	}
	r.targets = targets
	r.config.Routees = append(vivid.ActorRefs{}, refs...)
	r.next = 0
	for _, target := range targets {
		c.Watch(target.ref)
	}
	return nil
}
func (r *routerActor) selectTarget(message vivid.Message) (index int, err error) {
	defer func() {
		if p := recover(); p != nil {
			if cause, ok := p.(error); ok {
				err = vivid.ErrorRouterSelection.With(cause)
			} else {
				err = vivid.ErrorRouterSelection.WithMessage("selector panicked")
			}
		}
	}()
	if r.config.Selector != nil {
		refs := make(vivid.ActorRefs, len(r.targets))
		for i, target := range r.targets {
			refs[i] = target.ref
		}
		index, err = r.config.Selector(message, refs)
		if err != nil {
			return 0, vivid.ErrorRouterSelection.With(err)
		}
		if index < 0 || index >= len(r.targets) {
			return 0, vivid.ErrorRouterSelection
		}
		return index, nil
	}
	switch r.config.Strategy {
	case vivid.RouterRandom:
		return rand.IntN(len(r.targets)), nil
	case vivid.RouterConsistentHash:
		key, e := r.config.HashKey(message)
		if e != nil {
			return 0, vivid.ErrorRouterSelection.With(e)
		}
		if len(key) > 4096 {
			return 0, vivid.ErrorRouterSelection
		}
		var best uint64
		for i, target := range r.targets {
			hash := fnv.New64a()
			_, _ = hash.Write([]byte(key))
			_, _ = hash.Write([]byte{0})
			_, _ = hash.Write([]byte(target.ref.String()))
			score := hash.Sum64()
			// 混合高低位，避免相邻目标后缀使 rendezvous 排名长期相关。
			score ^= score >> 33
			score *= 0xff51afd7ed558ccd
			score ^= score >> 33
			score *= 0xc4ceb9fe1a85ec53
			score ^= score >> 33
			if i == 0 || score > best {
				best, index = score, i
			}
		}
		return index, nil
	default:
		index = int(r.next % uint64(len(r.targets)))
		r.next++
		return index, nil
	}
}
func (r *routerActor) forward(c *Context, target routerTarget, message vivid.Message) {
	ref := target.ref
	destination := vivid.ActorRef(ref)
	if target.endpoint != nil {
		destination, _ = NewRef(ref.address, wire.Path)
		message = &wire.Delivery{Cluster: c.system.services.clusterName(), Instance: target.endpoint.NodeID, Service: r.config.Service, Registration: target.endpoint.ID, Message: message}
	}
	if destination.GetAddress() == c.ref.GetAddress() && target.endpoint == nil {
		value, ok := c.system.actorContexts.Load(ref.path)
		owner, valid := value.(*Context)
		if !ok || !valid || atomic.LoadInt32(&owner.state) != running || ref.events != nil && owner.ref.(*Ref).events != ref.events {
			r.reject(c, vivid.ErrorActorDeaded)
			return
		}
		owner.mailbox.Enqueue(routedEnvelope(c.envelop, c.Sender(), owner.ref, message))
	} else {
		c.system.ResolveMailbox(destination).Enqueue(routedEnvelope(c.envelop, c.Sender(), destination, message))
	}
	r.stats.Routed++
	if c.system.observer != nil {
		c.observeStage(observability.KindRouter, observability.PhaseRoute, observability.OutcomeOK, observability.ReasonNone, 0)
	}
}
func (r *routerActor) reject(c *Context, err error) {
	r.stats.Rejected++
	c.system.rejectRouted(c.envelop, err)
}
func (r *routerActor) refresh(c *Context) {
	if r.refreshing {
		return
	}
	r.refreshing = true
	registry := c.system.services
	name := r.config.Service
	timeout := r.config.DiscoveryTimeout
	// 发现自己的截止先返回部分结果，续接守卫另留有界调度时间，避免同一截止的竞争吞掉健康端点。
	_, err := c.Async().Task(timeout+time.Second, func(ctx context.Context) (vivid.Message, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		listing, err := registry.Lookup(ctx, name)
		return routerListing{listing, err}, nil
	}, func(ctx vivid.ActorContext, result vivid.AsyncResult) {
		defer r.publish(ctx.(*Context))
		r.refreshing = false
		r.targets = nil
		r.stats.DiscoveryComplete = false
		r.stats.DiscoveryFailed = result.Error != nil
		if value, ok := result.Message.(routerListing); ok {
			r.stats.DiscoveryAt = value.listing.ObservedAt
			r.stats.DiscoveryComplete = value.listing.Complete
			r.stats.DiscoveryFailed = value.err != nil
			for _, endpoint := range value.listing.Endpoints {
				if endpoint.Ref.Equals(ctx.Ref()) {
					continue
				}
				copy := endpoint
				r.targets = append(r.targets, routerTarget{ref: endpoint.Ref.(*Ref), endpoint: &copy})
			}
			slices.SortFunc(r.targets, func(a, b routerTarget) int { return strings.Compare(a.ref.String(), b.ref.String()) })
		}
		if !r.stopping {
			_, _ = ctx.Scheduler().Once(ctx.Ref(), r.config.RefreshInterval, &routerRefresh{r})
		}
	})
	if err != nil {
		r.refreshing = false
		r.stats.DiscoveryFailed = true
		_, _ = c.Scheduler().Once(c.ref, r.config.RefreshInterval, &routerRefresh{r})
	}
}

func (r *routerActor) publish(c *Context) {
	if c.observation == nil || c.observation.metricsOnly {
		return
	}
	c.observation.mu.Lock()
	c.observation.snapshot.RouterKnown = true
	c.observation.snapshot.Router = observability.RouterState{Availability: observability.Available, UpdatedAt: time.Now(), Targets: len(r.targets), Received: r.stats.Received, Routed: r.stats.Routed, Rejected: r.stats.Rejected, Broadcasts: r.stats.Broadcasts, DiscoveryAt: r.stats.DiscoveryAt, DiscoveryComplete: r.stats.DiscoveryComplete, DiscoveryFailed: r.stats.DiscoveryFailed, WorkerFailed: r.failed != nil}
	c.observation.publishLocked()
	c.observation.mu.Unlock()
}
