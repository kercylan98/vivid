package actor

import (
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
)

// ClusterManagement 仅供独立运维工具使用，不嵌入 ActorSystem 或 Cluster。
type ClusterManagement struct{ system *System }

func NewClusterManagement(system vivid.ActorSystem) (*ClusterManagement, error) {
	s, ok := system.(*System)
	if !ok || s == nil {
		return nil, vivid.ErrorIllegalArgument.WithMessage("cluster management requires a local Vivid actor system")
	}
	return &ClusterManagement{system: s}, nil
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
	return c.system.coordinationStatus(timeout...)
}

func (c *ClusterManagement) Configuration(timeout ...time.Duration) vivid.Future[vivid.CoordinationConfiguration] {
	return c.system.coordinationConfiguration(timeout...)
}

func (c *ClusterManagement) PrepareNode(request clusterstore.CoordinationLearnerRequest) vivid.Future[clusterstore.CoordinationLearnerPreparation] {
	return c.system.prepareCoordinationLearner(request)
}

func (c *ClusterManagement) Node(id uint64, timeout ...time.Duration) vivid.Future[clusterstore.CoordinationLearnerPreparation] {
	return c.system.coordinationLearner(id, timeout...)
}

func (c *ClusterManagement) AddNode(id uint64, timeout time.Duration) vivid.Future[vivid.CoordinationConfigurationResult] {
	ref, err := c.system.coordinationTarget()
	if err == nil && (id == 0 || timeout < 0) {
		err = vivid.ErrorIllegalArgument
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfigurationResult](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfigurationResult](c.system.Ask(ref, clusterstore.NewClusterNodeAdmission(id, timeout), 0))
}

func (c *ClusterManagement) ReplaceMember(request vivid.CoordinationMemberReplacement) vivid.Future[vivid.CoordinationMemberReplacementStatus] {
	return c.system.replaceCoordinationMember(request)
}

func (c *ClusterManagement) ChangeMembers(request vivid.CoordinationConfigurationChange) vivid.Future[vivid.CoordinationConfigurationResult] {
	return c.system.changeCoordinationConfiguration(request)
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
