package actor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/utils"
	"github.com/kercylan98/vivid/internal/virtual"
)

// virtualCluster 只为已取得并发名额的投递启动任务，没有额外等待队列。
type virtualCluster struct {
	router    *virtualRouter
	client    *virtualOwnershipClient
	ctx       context.Context
	cancel    context.CancelFunc
	workers   sync.WaitGroup // 协调器锁内登记；关闭准入后才等待
	balancing bool
}

func (s *System) initializeVirtualCluster() error {
	cluster := s.options.ClusterOptions
	if cluster == nil {
		return nil
	}
	if len(cluster.CoordinationMembers) == 0 {
		if len(s.options.VirtualActors) != 0 {
			return vivid.ErrorIllegalArgument.With(vivid.ErrorCoordinationNotEnabled).WithMessage("cluster virtual actor hosts require coordination members")
		}
		return nil
	}
	if err := cluster.Validate(); err != nil {
		return err
	}
	if cluster.Sharding != nil {
		s.virtualShards = make([]*virtualCoordinator, len(cluster.Sharding.Shards))
		for i := range s.virtualShards {
			v := s.virtualCoordinator
			if i != 0 {
				v = newVirtualCoordinator(s)
			}
			s.virtualShards[i] = v
			config := coordinationShardConfig(cluster, uint32(i), 0)
			if err := s.initializeVirtualCoordinator(v, config, coordinationShardPath(uint32(i))); err != nil {
				return err
			}
		}
		return nil
	}
	return s.initializeVirtualCoordinator(s.virtualCoordinator, coordinationInitialConfig(cluster, 0), "/"+coordinationActorName)
}

func (s *System) initializeVirtualCoordinator(v *virtualCoordinator, config clusterstore.RaftConfig, actorPath string) error {
	cluster, o := s.options.ClusterOptions, s.options.ClusterOptions.VirtualActorRouting
	address, ok := utils.NormalizeRemoteAddress(s.options.RemotingAdvertiseAddress)
	if !ok || s.options.RemotingBindAddress == "" {
		return vivid.ErrorIllegalArgument.WithMessage("cluster virtual actors require Remoting")
	}
	owner, err := clusterstore.NewVirtualOwner(address)
	if err != nil {
		return vivid.ErrorIllegalArgument.With(err)
	}
	routes := make(map[uint64]vivid.ActorRef, len(config.Voters)+len(config.Learners))
	for _, id := range append(append([]uint64(nil), config.Voters...), config.Learners...) {
		ref, err := NewRef(cluster.CoordinationMembers[id], actorPath)
		if err != nil {
			return vivid.ErrorIllegalArgument.With(err)
		}
		routes[id] = ref
	}
	config.NodeID = config.Voters[0]
	client, err := newVirtualOwnershipClient(s, config, routes, owner)
	if err != nil {
		return err
	}
	client.session.interval, client.session.failureTimeout, client.session.timeout = o.HeartbeatInterval, o.FailureTimeout, o.Timeout
	client.observations.limit = o.CacheCapacity
	router, err := newVirtualRouter(client, o.CacheCapacity, o.RoutingConcurrency, o.FirstCandidates)
	if err != nil {
		return vivid.ErrorIllegalArgument.With(err)
	}
	if err = v.configureOwnership(client, o.Timeout); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(s.options.Context)
	v.cluster = &virtualCluster{router: router, client: client, ctx: ctx, cancel: cancel}
	return nil
}

func (v *virtualCoordinator) dispatchCluster(delivery virtualDelivery) error {
	deadline := time.Now().Add(v.system.options.ClusterOptions.VirtualActorRouting.Timeout)
	if v.clusterError != nil {
		return v.clusterError
	}
	identity, ok := delivery.recipient.(virtual.Identity)
	if !ok || identity == nil || delivery.system || !virtual.ValidDeliveryMessage(delivery.message) {
		return vivid.ErrorIllegalArgument
	}
	key := virtualKey{identity.Kind(), identity.Name()}
	if _, err := clusterstore.VirtualOwnershipKey(key.kind, key.name); err != nil {
		return vivid.ErrorIllegalArgument.With(err)
	}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return vivid.ErrorActorSystemStopped
	}
	if delivery.request != nil && delivery.request.IsCompleted() {
		v.mu.Unlock()
		return nil
	}
	c := v.cluster
	select {
	case c.router.slots <- struct{}{}:
		c.workers.Add(1)
	default:
		v.mu.Unlock()
		return vivid.ErrorVirtualRouteOverloaded
	}
	v.mu.Unlock()
	go func() {
		defer c.workers.Done()
		defer func() { <-c.router.slots }()
		defer func() {
			if fault := recover(); fault != nil {
				v.fail(delivery, vivid.ErrorVirtualOutcomeUnknown.With(vivid.ErrorFutureUnexpected.With(fmt.Errorf("virtual routing panic: %v", fault))))
			}
		}()
		ctx, cancel := context.WithDeadline(c.ctx, deadline)
		defer cancel()
		if v.system.observer != nil {
			ctx = virtualObservationContext(ctx, virtualObservation{delivery.trace, delivery.requestID, delivery.messageID})
		}
		if delivery.request != nil {
			if delivery.request.IsCompleted() {
				return
			}
			// 观察原 Ask 生命周期；已结束的调用不继续解析或等待准入。
			stop := context.AfterFunc(virtualRequestContext{Context: context.Background(), done: delivery.request.Done()}, cancel)
			defer stop()
		}
		status, err := c.router.routeReserved(ctx, key, delivery.sender, delivery.message)
		if err == nil && status == virtual.DeliveryAccepted {
			return // 只收到入队回执；Ask 继续由业务应答完成。
		}
		if c.ctx.Err() != nil {
			err = vivid.ErrorActorSystemStopped.With(err)
		} else {
			err = publicVirtualRouteError(status, err)
		}
		v.fail(delivery, err)
	}()
	return nil
}

// virtualRequestContext 只暴露内部 Future 的结束信号，不扩张公共 Future 接口。
type virtualRequestContext struct {
	context.Context
	done <-chan struct{}
}

func (c virtualRequestContext) Done() <-chan struct{} { return c.done }
func (c virtualRequestContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

func publicVirtualRouteError(status virtual.DeliveryStatus, err error) error {
	switch {
	case errors.Is(err, errVirtualDeliveryUnknown), errors.Is(err, errVirtualActivationUnknown), errors.Is(err, clusterstore.ErrRaftOutcomeUnknown):
		return vivid.ErrorVirtualOutcomeUnknown.With(err)
	case errors.Is(err, clusterstore.ErrVirtualOwnershipConflict):
		return vivid.ErrorVirtualOwnershipConflict.With(err)
	case errors.Is(err, vivid.ErrorActorSystemStopped), errors.Is(err, vivid.ErrorActorSpawnFailed), errors.Is(err, vivid.ErrorVirtualPendingMessagesFull):
		return err
	case errors.Is(err, vivid.ErrorVirtualActivationLimitReached):
		return err
	case errors.Is(err, errVirtualRouterBusy), status == virtual.DeliveryOverloaded:
		return vivid.ErrorVirtualRouteOverloaded.With(err)
	default:
		return vivid.ErrorVirtualRouteUnavailable.With(err)
	}
}
