package vivid

import (
	"maps"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/kercylan98/vivid/internal/utils"
)

type ActorSystemClusterOption func(options *ActorSystemClusterOptions)

func NewActorSystemClusterOptions(options ...ActorSystemClusterOption) *ActorSystemClusterOptions {
	opts := &ActorSystemClusterOptions{
		LaunchDelay:             time.Duration(rand.IntN(950)+50) * time.Millisecond,
		GossipInterval:          200 * time.Millisecond,
		GossipPeersCount:        5,
		MaxConcurrentProbes:     5,
		GracefulShutdownTimeout: 10 * time.Second,
		JoinTimeout:             3 * time.Second,
		ProbeTimeout:            3 * time.Second,
		ReachabilityTTL:         10 * time.Second,
		MemberRetention:         10 * time.Minute,
		MemberLimit:             65536,
	}
	for _, option := range options {
		option(opts)
	}
	return cloneClusterOptions(opts)
}

func cloneClusterOptions(options *ActorSystemClusterOptions) *ActorSystemClusterOptions {
	if options == nil {
		return nil
	}
	copy := *options
	copy.Seeds = slices.Clone(options.Seeds)
	copy.CoordinationMembers = maps.Clone(options.CoordinationMembers)
	copy.CoordinationLearners = slices.Clone(options.CoordinationLearners)
	copy.Coordination = cloneCoordinationOptions(options.Coordination)
	copy.Sharding = cloneShardingOptions(options.Sharding)
	copy.VirtualActors = cloneVirtualRoutingOptions(options.VirtualActors)
	if options.GossipUDP != nil {
		udp := *options.GossipUDP
		udp.Key = slices.Clone(udp.Key)
		copy.GossipUDP = &udp
	}
	return &copy
}

type ActorSystemClusterOptions struct {
	Name                    string                      // 逻辑集群名称，必填，区分大小写，最多 128 字节
	DataCenter              string                      // 本实例所属机房，空表示未声明，区分大小写，最多 128 字节
	Seeds                   []string                    // 集群种子节点地址列表
	Bootstrap               bool                        // 配置了种子时仍主动独立启动，默认 false
	LaunchDelay             time.Duration               // 延迟启动时间，避免所有节点同时启动，导致集群瞬间压力过大，通常以随机值设置，默认 50~1000ms
	GossipInterval          time.Duration               // 周期交换视图与本地稳定采样的间隔，默认 200 ms
	ObserveGossipTraffic    bool                        // 显式启用有界逐边 Gossip 观测，默认关闭
	GossipPeersCount        int                         // 每轮 Gossip 最多联络的目标地址数量，默认 5
	MaxConcurrentProbes     int                         // 未完成直接往返观察的最大地址数量，默认 5，与每轮发送数量独立
	GracefulShutdownTimeout time.Duration               // 优雅退出超时时间，默认 10 秒
	JoinTimeout             time.Duration               // 每个种子的初始加入总超时，包含有限重发，默认 3 秒
	ProbeTimeout            time.Duration               // Gossip 直接往返的等待预算，默认 3 秒
	ReachabilityTTL         time.Duration               // 可达性观察结果的有效期，默认 10 秒
	MemberRetention         time.Duration               // 未得到新鲜直接应答的成员保留时间，默认 10 分钟；不代表故障判定
	MemberLimit             int                         // 本地成员登记上限（含自身），默认 65536
	GossipUDP               *ClusterGossipUDPOptions    // 可选的认证 UDP 探测；nil 使用可靠传输
	CoordinationMembers     map[uint64]string           // 初始登记协调成员，编号跨重启稳定，不根据成员发现自动扩缩容
	CoordinationLearners    []uint64                    // 初始不投票成员的编号，其余登记成员初始为 voter
	Coordination            *ClusterCoordinationOptions // 本节点托管协调副本；nil 不托管
	Storage                 ClusterStorageOptions       // 集群共享存储与虚拟 Actor 状态保护额度，所有成员使用同一声明
	Sharding                *ClusterShardingOptions     // 固定业务分片目录及副本地域放置；nil 沿用单组
	VirtualActors           *VirtualActorRoutingOptions // 启用虚拟 Actor 逻辑路由；nil 仅本地激活
}

// Validate 校验集群参数，不修改调用方配置，也不解析 DNS。
func (o *ActorSystemClusterOptions) Validate() error {
	if o == nil {
		return ErrorIllegalArgument.WithMessage("cluster options are nil")
	}
	if err := o.Storage.Validate(); err != nil {
		return err
	}
	if !utils.IsValidClusterLabel(o.Name) {
		return ErrorIllegalArgument.WithMessage("cluster name must be valid UTF-8, 1 to 128 bytes, without whitespace or control characters")
	}
	if o.DataCenter != "" && !utils.IsValidClusterLabel(o.DataCenter) {
		return ErrorIllegalArgument.WithMessage("cluster data center must be empty or valid UTF-8, 1 to 128 bytes, without whitespace or control characters")
	}
	if o.LaunchDelay < 0 || o.GossipInterval <= 0 || o.GossipPeersCount <= 0 || o.MaxConcurrentProbes <= 0 || o.GracefulShutdownTimeout <= 0 || o.JoinTimeout <= 0 || o.ProbeTimeout <= 0 || o.ReachabilityTTL <= 0 {
		return ErrorIllegalArgument.WithMessage("cluster launch delay must be non-negative; gossip interval, peers count, max concurrent probes, shutdown timeout, join timeout, probe timeout and reachability TTL must be positive")
	}
	if o.MemberRetention <= o.ProbeTimeout || o.MemberLimit < 1 {
		return ErrorIllegalArgument.WithMessage("cluster member retention must exceed probe timeout and member limit must be positive")
	}
	if err := o.GossipUDP.validate(); err != nil {
		return err
	}
	for _, seed := range o.Seeds {
		if _, ok := utils.NormalizeRemoteAddress(seed); !ok {
			return ErrorIllegalArgument.WithMessage("invalid cluster seed address: " + seed)
		}
	}
	if len(o.CoordinationMembers) > 0 || len(o.CoordinationLearners) > 0 || o.Coordination != nil || o.VirtualActors != nil || o.Sharding != nil {
		if err := validateCoordinationMembers(o.CoordinationMembers); err != nil {
			return err
		}
		learners := make(map[uint64]bool, len(o.CoordinationLearners))
		for _, id := range o.CoordinationLearners {
			if o.CoordinationMembers[id] == "" || learners[id] {
				return ErrorIllegalArgument.WithMessage("coordination learners require distinct registered member IDs")
			}
			learners[id] = true
		}
		if len(learners) == len(o.CoordinationMembers) {
			return ErrorIllegalArgument.WithMessage("coordination requires at least one initial voter")
		}
	}
	if o.Coordination != nil {
		if err := o.Coordination.Validate(); err != nil {
			return err
		}
		if err := o.Coordination.Bootstrap.validate(o.Name, o.Coordination.NodeID); err != nil {
			return err
		}
		_, registered := o.CoordinationMembers[o.Coordination.NodeID]
		if !registered && o.Coordination.Bootstrap == nil || registered && o.Coordination.Bootstrap != nil {
			return ErrorIllegalArgument.WithMessage("coordination node ID requires initial membership or an exclusive bootstrap identity")
		}
		if bootstrap := o.Coordination.Bootstrap; bootstrap != nil {
			for _, member := range o.CoordinationMembers {
				address, _ := utils.NormalizeRemoteAddress(member)
				if address == bootstrap.Address {
					return ErrorIllegalArgument.WithMessage("coordination bootstrap address conflicts with an initial member")
				}
			}
		}
	}
	if err := o.Sharding.validate(o); err != nil {
		return err
	}
	if o.VirtualActors != nil {
		return o.VirtualActors.Validate()
	}
	return nil
}

// WithActorSystemClusterName 设置必填的逻辑集群名称；只有名称完全相同的节点才交换成员视图。
// 名称不作为认证凭据，不能替代 TLS 或业务授权。
func WithActorSystemClusterName(name string) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.Name = name }
}

// WithActorSystemClusterDataCenter 声明本次启动所属的机房，空表示未声明；修改需重新创建系统。
// 标识随成员视图传播，用于新观察与其余 Gossip 发送的机房轮换，不改变集群隔离、业务路由或授权规则。
func WithActorSystemClusterDataCenter(dataCenter string) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.DataCenter = dataCenter }
}

// WithActorSystemClusterProbeTimeout 设置一次 Gossip 直接往返的总等待预算，重复发送不延长预算。
func WithActorSystemClusterProbeTimeout(timeout time.Duration) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.ProbeTimeout = timeout }
}

// WithActorSystemClusterMaxConcurrentProbes 设置未完成直接往返观察的最大地址数量。
// 与 GossipPeersCount 的每轮发送数量独立；成员准入核实另受同一上限约束，分别计数。
func WithActorSystemClusterMaxConcurrentProbes(count int) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.MaxConcurrentProbes = count }
}

// WithActorSystemClusterMemberRetention 设置成员保留时间，须大于 ProbeTimeout；回收后再次发现需核实当前实例。
func WithActorSystemClusterMemberRetention(retention time.Duration) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.MemberRetention = retention }
}

// WithActorSystemClusterMemberLimit 设置本地成员登记上限，含自身；满额不接纳新地址。
func WithActorSystemClusterMemberLimit(limit int) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.MemberLimit = limit }
}

// WithActorSystemClusterReachabilityTTL 设置本地可达性观察的有效期，过期后回到 Unknown。
func WithActorSystemClusterReachabilityTTL(ttl time.Duration) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.ReachabilityTTL = ttl }
}

// WithActorSystemClusterBootstrap 显式允许独立启动，并在 Up 后继续联络配置的种子。
func WithActorSystemClusterBootstrap(bootstrap bool) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.Bootstrap = bootstrap }
}

// WithActorSystemClusterJoinTimeout 设置每个去重后的非本地种子的加入总超时，包含有限重发和本地响应处理等待。
func WithActorSystemClusterJoinTimeout(timeout time.Duration) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.JoinTimeout = timeout }
}

// WithActorSystemClusterOptions 返回一个 ActorSystemOption，用于启用并配置 ActorSystem 的集群。
// 首次调用创建默认选项；后续调用依次修改已有配置，不重置未指定的字段。
// 未传入子选项时也会启用集群，启动前仍需明确设置名称并启用 Remoting。
//
// 参数：
//   - opts ...ActorSystemClusterOption: 可选参数，链式扩展集群选项。
//
// 返回值：
//   - ActorSystemOption: 可传给 NewActorSystem 或其它配置参数的 Option 函数。
func WithActorSystemClusterOptions(opts ...ActorSystemClusterOption) ActorSystemOption {
	return func(o *ActorSystemOptions) {
		var options = o.ClusterOptions
		if options == nil {
			options = NewActorSystemClusterOptions()
		}
		for _, opt := range opts {
			opt(options)
		}
		o.ClusterOptions = options
	}
}

// WithActorSystemClusterSeeds 返回一个 ActorSystemClusterOption，用于配置 ActorSystem 的集群种子节点地址列表。
//
// 参数：
//   - seeds: 集群种子节点地址列表。
//
// 返回值：
//   - ActorSystemClusterOption: 可传给 NewActorSystemClusterOptions 或其它配置参数的 Option 函数。
func WithActorSystemClusterSeeds(seeds ...string) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) {
		o.Seeds = append(o.Seeds, seeds...)
	}
}

// WithActorSystemClusterCoordinationMembers 配置本集群的初始登记成员，复制地址表。
// 业务节点与发送节点使用相同配置，不根据 Gossip 自动扩缩容。
func WithActorSystemClusterCoordinationMembers(members map[uint64]string) ActorSystemClusterOption {
	snapshot := maps.Clone(members)
	return func(o *ActorSystemClusterOptions) { o.CoordinationMembers = maps.Clone(snapshot) }
}

// WithActorSystemClusterCoordinationLearners 声明初始不投票成员，编号须来自同一成员地址表。
// 其余登记成员初始为 voter；恢复时仍使用原始声明，实际角色来自持久化配置。
func WithActorSystemClusterCoordinationLearners(ids ...uint64) ActorSystemClusterOption {
	snapshot := slices.Clone(ids)
	return func(o *ActorSystemClusterOptions) { o.CoordinationLearners = slices.Clone(snapshot) }
}

func WithActorSystemClusterLaunchDelay(delay time.Duration) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) {
		o.LaunchDelay = delay
	}
}

// WithActorSystemClusterGossipInterval 设置周期交换视图与本地稳定采样的间隔。
func WithActorSystemClusterGossipInterval(interval time.Duration) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) {
		o.GossipInterval = interval
	}
}

// WithActorSystemClusterGossipPeersCount 设置每轮 Gossip 最多联络的地址数量，不改变未完成观察上限。
func WithActorSystemClusterGossipPeersCount(count int) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) {
		o.GossipPeersCount = count
	}
}

func WithActorSystemClusterGracefulShutdownTimeout(timeout time.Duration) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) {
		o.GracefulShutdownTimeout = timeout
	}
}

// WithActorSystemClusterGossipTrafficObservation 启用本地有界 Gossip 收发观测。
// 通过 ves.ClusterGossipTrafficEvent 按至多每秒一次的批次发布，不记录载荷；不改变协议和探测预算。
func WithActorSystemClusterGossipTrafficObservation(enabled bool) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.ObserveGossipTraffic = enabled }
}
