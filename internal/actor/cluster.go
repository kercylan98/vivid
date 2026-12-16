package actor

import (
	"github.com/kercylan98/vivid"
	"time"
)

// cluster 只暴露日常使用能力，复用系统实例，不增加独立生命周期或请求资源。
type cluster struct{ system *System }

var _ vivid.Cluster = (*cluster)(nil)

func (s *System) Cluster() vivid.Cluster { return &s.cluster }

func (c *cluster) Ready(timeout ...time.Duration) vivid.Future[vivid.ClusterJoinResult] {
	return c.system.clusterReady(timeout...)
}

func (c *cluster) Snapshot(timeout ...time.Duration) vivid.Future[vivid.ClusterSnapshot] {
	return c.system.clusterSnapshot(timeout...)
}

func (c *cluster) VirtualRef(kind, name string) vivid.ActorRef {
	return c.system.virtualRef(kind, name)
}
