package actor

import (
	"context"
	"slices"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/gossip"
	"github.com/kercylan98/vivid/internal/utils"
)

// routingSnapshot 在首次发现时等待初始加入，共用原路由预算；不重试业务或更改全局加入状态。
func (s *System) routingSnapshot(ctx context.Context) (vivid.ClusterSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	joined := s.clusterReady(0)
	stop := context.AfterFunc(ctx, func() { joined.Close(ctx.Err()) })
	err := joined.Wait()
	stop()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	request := s.clusterSnapshot(0)
	stop = context.AfterFunc(ctx, func() { request.Close(ctx.Err()) })
	defer stop()
	return request.Result()
}

// prepareClusterSeeds 将固定协调成员同时作为默认发现入口，不从发现视图反推投票资格。
func (s *System) prepareClusterSeeds() {
	o := s.options.ClusterOptions
	if o == nil || len(o.Seeds) > 0 {
		return
	}
	addresses := make(map[string]bool, len(o.CoordinationMembers))
	for _, member := range o.CoordinationMembers {
		address, ok := utils.NormalizeRemoteAddress(member)
		if ok && address != s.options.RemotingAdvertiseAddress {
			addresses[address] = true
		}
	}
	for address := range addresses {
		o.Seeds = append(o.Seeds, address)
	}
	slices.Sort(o.Seeds)
}

func (s *System) clusterReady(timeout ...time.Duration) vivid.Future[vivid.ClusterJoinResult] {
	s.statusLock.Lock()
	defer s.statusLock.Unlock()
	switch s.status {
	case ready:
		return future.NewFutureFail[vivid.ClusterJoinResult](vivid.ErrorActorSystemNotStarted)
	case stopping, stop:
		return future.NewFutureFail[vivid.ClusterJoinResult](vivid.ErrorActorSystemStopped)
	}
	if s.options.ClusterOptions == nil {
		return future.NewFutureFail[vivid.ClusterJoinResult](vivid.ErrorClusterNotEnabled)
	}
	if s.clusterReadiness == nil {
		return future.NewFutureFail[vivid.ClusterJoinResult](vivid.ErrorGossipRequires.WithMessage("cluster is not initialized"))
	}
	var waitTimeout time.Duration
	if len(timeout) > 0 {
		waitTimeout = timeout[0]
	}
	return s.clusterReadiness.Wait(s, waitTimeout)
}

func (s *System) clusterSnapshot(timeout ...time.Duration) vivid.Future[vivid.ClusterSnapshot] {
	s.statusLock.Lock()
	defer s.statusLock.Unlock()
	switch s.status {
	case ready:
		return future.NewFutureFail[vivid.ClusterSnapshot](vivid.ErrorActorSystemNotStarted)
	case stopping, stop:
		return future.NewFutureFail[vivid.ClusterSnapshot](vivid.ErrorActorSystemStopped)
	}
	if s.options.ClusterOptions == nil {
		return future.NewFutureFail[vivid.ClusterSnapshot](vivid.ErrorClusterNotEnabled)
	}
	if s.gossipRef == nil {
		return future.NewFutureFail[vivid.ClusterSnapshot](vivid.ErrorGossipRequires.WithMessage("cluster is not initialized"))
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.ClusterSnapshot](s.Ask(s.gossipRef, gossip.SnapshotRequest{}, timeout...))
}
