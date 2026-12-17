package actor

import (
	"slices"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
)

// ClusterManagement 仅供独立运维工具使用，不嵌入 ActorSystem 或 Cluster。
type ClusterManagement struct {
	system *System
	shard  *uint32
}

func NewClusterManagement(system vivid.ActorSystem) (*ClusterManagement, error) {
	s, ok := system.(*System)
	if !ok || s == nil {
		return nil, vivid.ErrorIllegalArgument.WithMessage("cluster management requires a local Vivid actor system")
	}
	return &ClusterManagement{system: s}, nil
}

// Shard 选择本地托管分片，不把管理操作引入业务 Cluster 接口。
func (c *ClusterManagement) Shard(id uint32) (*ClusterManagement, error) {
	o := c.system.options.ClusterOptions
	if o == nil || o.Sharding == nil || int(id) >= len(o.Sharding.Shards) {
		return nil, vivid.ErrorIllegalArgument
	}
	return &ClusterManagement{system: c.system, shard: &id}, nil
}

func (c *ClusterManagement) target() (vivid.ActorRef, error) {
	if c.shard == nil {
		return c.system.coordinationTarget()
	}
	s := c.system
	s.statusLock.Lock()
	state := s.status
	s.statusLock.Unlock()
	if state == ready || state == starting {
		return nil, vivid.ErrorActorSystemNotStarted
	}
	if state == stopping || state == stop {
		return nil, vivid.ErrorActorSystemStopped
	}
	o := s.options.ClusterOptions.Sharding
	p := o.Shards[*c.shard]
	if o.NodeID == 0 || !slices.Contains(p.Voters, o.NodeID) && !slices.Contains(p.Learners, o.NodeID) && o.Bootstraps[*c.shard] == nil {
		return nil, vivid.ErrorCoordinationNotEnabled
	}
	return NewRef(s.Ref().GetAddress(), coordinationShardPath(*c.shard))
}

// Ready 等待本次启动的初始加入结果，属于启动编排和诊断能力。
func (c *ClusterManagement) Ready(timeout ...time.Duration) vivid.Future[vivid.ClusterJoinResult] {
	return c.system.clusterReady(timeout...)
}

// Snapshot 查询本地成员及可达性观察，属于诊断能力。
func (c *ClusterManagement) Snapshot(timeout ...time.Duration) vivid.Future[vivid.ClusterSnapshot] {
	return c.system.clusterSnapshot(timeout...)
}

func (c *ClusterManagement) Status(timeout ...time.Duration) vivid.Future[vivid.CoordinationStatus] {
	ref, err := c.target()
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationStatus](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationStatus](c.system.Ask(ref, clusterstore.CoordinationStatusRequest{}, timeout...))
}

func (c *ClusterManagement) Configuration(timeout ...time.Duration) vivid.Future[vivid.CoordinationConfiguration] {
	ref, err := c.target()
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfiguration](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfiguration](c.system.Ask(ref, clusterstore.CoordinationConfigurationRequest{}, timeout...))
}

func (c *ClusterManagement) PrepareNode(request clusterstore.CoordinationLearnerRequest) vivid.Future[clusterstore.CoordinationLearnerPreparation] {
	ref, err := c.target()
	if err == nil {
		err = request.Validate()
	}
	if err != nil {
		return future.NewFutureFail[clusterstore.CoordinationLearnerPreparation](err)
	}
	return vivid.NewTypedFuture[vivid.Message, clusterstore.CoordinationLearnerPreparation](c.system.Ask(ref, clusterstore.NewCoordinationLearnerRequest(request), 0))
}

func (c *ClusterManagement) Node(id uint64, timeout ...time.Duration) vivid.Future[clusterstore.CoordinationLearnerPreparation] {
	ref, err := c.target()
	if err == nil && id == 0 {
		err = vivid.ErrorIllegalArgument
	}
	if err != nil {
		return future.NewFutureFail[clusterstore.CoordinationLearnerPreparation](err)
	}
	return vivid.NewTypedFuture[vivid.Message, clusterstore.CoordinationLearnerPreparation](c.system.Ask(ref, clusterstore.NewCoordinationLearnerQuery(id), timeout...))
}

// ObserveNode 在同一安全完成点取得分片与目标准备状态，避免业务写入使两次观察错位。
func (c *ClusterManagement) ObserveNode(id uint64, timeout ...time.Duration) vivid.Future[clusterstore.ShardObservation] {
	ref, err := c.target()
	if err == nil && id == 0 {
		err = vivid.ErrorIllegalArgument
	}
	if err != nil {
		return future.NewFutureFail[clusterstore.ShardObservation](err)
	}
	return vivid.NewTypedFuture[vivid.Message, clusterstore.ShardObservation](c.system.Ask(ref, clusterstore.RaftObservationRequest{NodeID: id}, timeout...))
}

func (c *ClusterManagement) AddNode(id uint64, timeout time.Duration) vivid.Future[vivid.CoordinationConfigurationResult] {
	ref, err := c.target()
	if err == nil && (id == 0 || timeout < 0) {
		err = vivid.ErrorIllegalArgument
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfigurationResult](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfigurationResult](c.system.Ask(ref, clusterstore.NewClusterNodeAdmission(id, timeout), 0))
}

func (c *ClusterManagement) ReplaceMember(request vivid.CoordinationMemberReplacement) vivid.Future[vivid.CoordinationMemberReplacementStatus] {
	ref, err := c.target()
	if err == nil {
		err = request.Validate()
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationMemberReplacementStatus](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationMemberReplacementStatus](c.system.Ask(ref, clusterstore.CoordinationReplacementRequest{Request: request}, 0))
}

func (c *ClusterManagement) ChangeMembers(request vivid.CoordinationConfigurationChange) vivid.Future[vivid.CoordinationConfigurationResult] {
	ref, err := c.target()
	if err == nil {
		err = request.Validate()
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfigurationResult](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfigurationResult](c.system.Ask(ref, clusterstore.NewCoordinationChangeRequest(request), 0))
}

func (c *ClusterManagement) DrainVirtualActors(timeout ...time.Duration) error {
	return c.system.drainVirtualActors(timeout...)
}

func (c *ClusterManagement) LookupOwnership(kind, name string, timeout ...time.Duration) vivid.Future[vivid.VirtualActorOwnership] {
	return c.system.lookupVirtualActorOwnership(kind, name, timeout...)
}

func (c *ClusterManagement) RevokeOwnership(expected vivid.VirtualActorOwnership, timeout ...time.Duration) vivid.Future[bool] {
	return c.system.revokeVirtualActorOwnership(expected, timeout...)
}
