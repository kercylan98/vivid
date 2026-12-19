package vivid

import (
	"context"
	"time"
)

// ServiceRegistry 登记本系统的普通 Actor。无集群时本地发现，有集群时查询当前成员。
// 发现是有界的即时观察，不提供全局就绪屏障、强一致目录、授权或投递成功保证。
type ServiceRegistry interface {
	Register(service string, ref ActorRef) (ServiceRegistration, error)
	Lookup(ctx context.Context, service string) (ServiceListing, error)
}

// ServiceRegistration 绑定具体 Actor 生命周期，成功重启保留；Close 和最终退出撤销登记。
type ServiceRegistration interface{ Close() }

type ServiceEndpoint struct {
	ID         string
	Ref        ActorRef
	NodeID     string
	DataCenter string
}

// ServiceListing 只包含本次确认的端点。Complete=false 或 error 表示部分节点未能确认，不能解释为服务不存在。
type ServiceListing struct {
	Endpoints  []ServiceEndpoint
	Nodes      []ServiceNodeResult
	ObservedAt time.Time
	Complete   bool
}

type ServiceNodeResult struct {
	Address    string
	InstanceID string
	Error      error
}

// WithActorService 在初始化时登记服务，失败回滚和最终退出自动撤销，不登记子 Actor。
func WithActorService(names ...string) ActorOption {
	copy := append([]string(nil), names...)
	return func(options *ActorOptions) { options.Services = append(options.Services, copy...) }
}
