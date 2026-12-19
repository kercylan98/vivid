package vivid

import (
	"maps"
	"time"
	"unicode/utf8"

	"github.com/kercylan98/vivid/internal/utils"
)

// VirtualActorRoutingOptions 配置本集群的虚拟 Actor 逻辑投递。
// 复用集群名称和 CoordinationMembers，不建立另一套集群身份。
// 优先机房只影响选址与再平衡，不改变逻辑身份或已有归属授权；所有节点应使用相同策略。
type VirtualActorRoutingOptions struct {
	PreferredDataCenters map[string]string              // kind 优先机房；无可用入口时回退，不能与同 kind 的 FirstCandidates 并用
	PreferredDataCenter  func(kind, name string) string // 按业务身份选择优先机房；空值沿用 kind 配置，须并发安全且不阻塞
	RebalanceInterval    time.Duration                  // 托管节点再平衡巡检间隔；0 使用 30s，负值关闭
	FirstCandidates      map[string]string              // 可选的 kind 首次入口；未指定时从集群成员中只读发现
	CacheCapacity        int                            // 系统级位置缓存上限；0 使用 4096
	RoutingConcurrency   int                            // 在途逻辑投递上限；0 使用 16，满额立即拒绝
	Timeout              time.Duration                  // 一次解析、激活和准入的总预算；0 使用 5s
	HeartbeatInterval    time.Duration                  // 托管节点会话续约周期；0 使用 1s
	FailureTimeout       time.Duration                  // 观察同一续约版本的接管等待窗口；0 使用 10s
}

func cloneVirtualRoutingOptions(options *VirtualActorRoutingOptions) *VirtualActorRoutingOptions {
	if options == nil {
		return nil
	}
	copy := *options
	copy.FirstCandidates = maps.Clone(options.FirstCandidates)
	copy.PreferredDataCenters = maps.Clone(options.PreferredDataCenters)
	if copy.RebalanceInterval == 0 {
		copy.RebalanceInterval = 30 * time.Second
	}
	if copy.CacheCapacity == 0 {
		copy.CacheCapacity = 4096
	}
	if copy.RoutingConcurrency == 0 {
		copy.RoutingConcurrency = 16
	}
	if copy.Timeout == 0 {
		copy.Timeout = 5 * time.Second
	}
	if copy.HeartbeatInterval == 0 {
		copy.HeartbeatInterval = time.Second
	}
	if copy.FailureTimeout == 0 {
		copy.FailureTimeout = 10 * time.Second
	}
	return &copy
}

// Validate 校验路由参数，不修改原值；协调成员关系由集群配置校验。
func (o *VirtualActorRoutingOptions) Validate() error {
	if o == nil {
		return ErrorIllegalArgument.WithMessage("virtual routing options are nil")
	}
	n := cloneVirtualRoutingOptions(o)
	if n.CacheCapacity <= 0 || n.RoutingConcurrency <= 0 || n.Timeout <= 0 {
		return ErrorIllegalArgument.WithMessage("virtual routing requires positive capacity, concurrency and timeout")
	}
	if n.HeartbeatInterval <= 0 || n.FailureTimeout <= 0 || n.HeartbeatInterval > n.FailureTimeout/3 {
		return ErrorIllegalArgument.WithMessage("virtual owner failure timeout requires at least three heartbeat intervals")
	}
	for kind, dc := range n.PreferredDataCenters {
		if kind == "" || len(kind) > 1024 || !utf8.ValidString(kind) || !utils.IsValidClusterLabel(dc) || n.FirstCandidates[kind] != "" {
			return ErrorIllegalArgument.WithMessage("virtual placement requires a valid kind and data center without a fixed candidate")
		}
	}
	for kind, address := range n.FirstCandidates {
		if kind == "" || len(kind) > 1024 || !utf8.ValidString(kind) {
			return ErrorIllegalArgument.WithMessage("virtual first candidate requires a valid kind")
		}
		if _, ok := utils.NormalizeRemoteAddress(address); !ok {
			return ErrorIllegalArgument.WithMessage("virtual first candidate requires a remote address")
		}
	}
	return nil
}

// WithActorSystemClusterVirtualActorRouting 调整集群虚拟 Actor 路由策略，复制配置。
// 配置集群即使用集群作用域；省略本选项仍使用默认策略，发送节点不必注册工厂。
func WithActorSystemClusterVirtualActorRouting(options VirtualActorRoutingOptions) ActorSystemClusterOption {
	snapshot := cloneVirtualRoutingOptions(&options)
	return func(o *ActorSystemClusterOptions) { o.VirtualActorRouting = *cloneVirtualRoutingOptions(snapshot) }
}
