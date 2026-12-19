package vivid

import "time"

// RouterStrategy 只决定本次目标，不提供状态迁移、重投或跨 Worker 的顺序保证。
type RouterStrategy uint8

const (
	RouterRoundRobin RouterStrategy = iota
	RouterRandom
	RouterConsistentHash
)

// RouterConfig 描述 Pool、显式 Group 或服务 Group；通过对应构造函数创建。
// 回调在 Router 的消息线程执行，须快速返回；同一 Provider 每次返回独立 Actor。
type RouterConfig struct {
	PoolSize         int
	Provider         ActorProvider
	Routees          ActorRefs
	Service          string
	Strategy         RouterStrategy
	HashKey          func(Message) (string, error)
	Selector         func(Message, ActorRefs) (int, error)
	WorkerOptions    []ActorOption
	RefreshInterval  time.Duration
	DiscoveryTimeout time.Duration
	ListingTTL       time.Duration
}

type RouterOption func(*RouterConfig)

func routerConfig(options []RouterOption) RouterConfig {
	c := RouterConfig{RefreshInterval: time.Second, DiscoveryTimeout: 2 * time.Second, ListingTTL: 5 * time.Second}
	for _, option := range options {
		if option != nil {
			option(&c)
		}
	}
	return c
}

// NewRouterPool 创建固定大小的本地子 Actor 池；最终退出的 Worker 会补建，panic 沿用监督策略。
func NewRouterPool(size int, provider ActorProvider, options ...RouterOption) RouterConfig {
	c := routerConfig(options)
	c.PoolSize, c.Provider = size, provider
	return c
}

// NewRouterGroup 使用既有普通 Actor 引用；不拥有或停止目标，最终死亡后移除。
func NewRouterGroup(routees ActorRefs, options ...RouterOption) RouterConfig {
	c := routerConfig(options)
	c.Routees = append(ActorRefs{}, routees...)
	return c
}

// NewServiceRouter 跟踪 Services 中的服务，作用域随系统环境确定。
// 首次发现完成前、列表过期或无目标时立即拒绝，不缓存业务消息等待服务出现。
func NewServiceRouter(service string, options ...RouterOption) RouterConfig {
	c := routerConfig(options)
	c.Service = service
	return c
}

func WithRouterStrategy(strategy RouterStrategy) RouterOption {
	return func(c *RouterConfig) { c.Strategy = strategy }
}

// WithRouterConsistentHash 设置稳定业务键；目标集合变化时键可能改派，不迁移 Worker 状态。
func WithRouterConsistentHash(key func(Message) (string, error)) RouterOption {
	return func(c *RouterConfig) { c.Strategy, c.HashKey = RouterConsistentHash, key }
}

// WithRouterSelector 自定义选择，返回只读目标快照的索引；越界、错误和 panic 拒绝本条消息。
func WithRouterSelector(selectTarget func(Message, ActorRefs) (int, error)) RouterOption {
	return func(c *RouterConfig) { c.Selector = selectTarget }
}

func WithRouterWorkerOptions(options ...ActorOption) RouterOption {
	copy := append([]ActorOption(nil), options...)
	return func(c *RouterConfig) { c.WorkerOptions = append([]ActorOption(nil), copy...) }
}

// WithRouterDiscovery 调整刷新间隔、每次发现预算和列表有效期，三者必须为正且有效期至少覆盖前两者之和。
func WithRouterDiscovery(interval, timeout, ttl time.Duration) RouterOption {
	return func(c *RouterConfig) { c.RefreshInterval, c.DiscoveryTimeout, c.ListingTTL = interval, timeout, ttl }
}

// RouterBroadcast 显式向当前目标各尝试一次投递；只支持 Tell，Ask 会被拒绝且不会分发。
// 本地目标共享 Message，消息须按不可变对象使用；不汇总应答或提供原子广播。
type RouterBroadcast struct{ Message Message }

// RouterSetRoutees 替换显式 Group 的全部目标；Ask 成功返回 RouterSnapshot，不停止被移除目标。
type RouterSetRoutees struct{ Routees ActorRefs }

type RouterSnapshotRequest struct{}

// RouterSnapshot 由 Router 消息线程复制；Routed 是投递尝试，不代表目标接纳或业务成功。
// 邮箱排队与拒绝由现有 Actor/邮箱观测提供，不包含在此处 Received/Rejected 中。
type RouterSnapshot struct {
	Routees                                []string
	Received, Routed, Rejected, Broadcasts uint64
	DiscoveryAt                            time.Time
	DiscoveryComplete                      bool
	DiscoveryFailed                        bool
	WorkerFailed                           bool
}
