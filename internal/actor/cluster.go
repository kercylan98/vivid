package actor

import (
	"sync"
	"sync/atomic"

	"github.com/kercylan98/vivid"
)

// cluster 只暴露日常使用能力，复用系统实例，不增加独立生命周期或请求资源。
type cluster struct {
	system       *System
	storeControl *raftControlClient
	storeError   error
	storeSlots   chan struct{}
	stores       []*raftControlClient // 按固定逻辑片索引，片间不共享等待额度
	storeLimits  []chan struct{}
	virtualCalls atomic.Int32 // 所有调用流共用的待处理额度，不随句柄数量扩大
	callsMu      sync.Mutex
	callsWorkers sync.WaitGroup                  // 关闭准入后等待流调度退出，不在持锁或业务回调内等待。
	callStreams  map[*virtualCallStream]struct{} // 仅登记正在处理的调用流，数量受系统额度限制
	callsClosed  bool
}

var _ vivid.Cluster = (*cluster)(nil)

func (s *System) Cluster() vivid.Cluster { return &s.cluster }

func (c *cluster) VirtualRef(kind, name string) vivid.ActorRef {
	return c.system.virtualRef(kind, name)
}
