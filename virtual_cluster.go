package vivid

import (
	"maps"
	"time"
	"unicode/utf8"

	"github.com/kercylan98/vivid/internal/utils"
)

// VirtualActorRoutingOptions 配置本集群的虚拟 Actor 逻辑投递。
// 复用集群名称和 CoordinationMembers，不建立另一套集群身份。
type VirtualActorRoutingOptions struct {
	FirstCandidates    map[string]string // kind 的首次激活入口；只在归属不存在时使用
	CacheCapacity      int               // 系统级位置缓存上限；0 使用 4096
	RoutingConcurrency int               // 在途逻辑投递上限；0 使用 16，满额立即拒绝
	Timeout            time.Duration     // 一次解析、激活和准入的总预算；0 使用 5s
}

func cloneVirtualRoutingOptions(options *VirtualActorRoutingOptions) *VirtualActorRoutingOptions {
	if options == nil {
		return nil
	}
	copy := *options
	copy.FirstCandidates = maps.Clone(options.FirstCandidates)
	if copy.CacheCapacity == 0 {
		copy.CacheCapacity = 4096
	}
	if copy.RoutingConcurrency == 0 {
		copy.RoutingConcurrency = 16
	}
	if copy.Timeout == 0 {
		copy.Timeout = 5 * time.Second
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

// WithActorSystemClusterVirtualActors 启用集群虚拟 Actor；复制配置，Tell/Ask 按归属路由。
// 发送节点不必注册 Provider；未设置候选的 kind 只能联系已有归属，不自动放置或接管。
func WithActorSystemClusterVirtualActors(options VirtualActorRoutingOptions) ActorSystemClusterOption {
	snapshot := cloneVirtualRoutingOptions(&options)
	return func(o *ActorSystemClusterOptions) { o.VirtualActors = cloneVirtualRoutingOptions(snapshot) }
}
