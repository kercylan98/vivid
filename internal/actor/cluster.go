package actor

import "github.com/kercylan98/vivid"

// cluster 只暴露日常使用能力，复用系统实例，不增加独立生命周期或请求资源。
type cluster struct {
	system       *System
	storeControl *raftControlClient
	storeError   error
	storeSlots   chan struct{}
	stores       []*raftControlClient // 按固定逻辑片索引，片间不共享等待额度
	storeLimits  []chan struct{}
}

var _ vivid.Cluster = (*cluster)(nil)

func (s *System) Cluster() vivid.Cluster { return &s.cluster }

func (c *cluster) VirtualRef(kind, name string) vivid.ActorRef {
	return c.system.virtualRef(kind, name)
}
