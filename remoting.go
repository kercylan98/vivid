package vivid

import (
	"crypto/tls"
	"math"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

// ActorSystemRemotingOption 定义一个用来配置 ActorSystemRemotingOptions 的函数签名。
// 开发者可通过一组链式 Option 函数灵活配置远程通信相关的高级参数，实现高度可扩展的定制能力。
type ActorSystemRemotingOption func(options *ActorSystemRemotingOptions)

func NewActorSystemRemotingOptions(opts ...ActorSystemRemotingOption) ActorSystemRemotingOptions {
	options := &ActorSystemRemotingOptions{
		ConnectionsPerAddress:   4,
		ReconnectLimit:          10,
		ReconnectInitialDelay:   500 * time.Millisecond,
		ReconnectMaxDelay:       10 * time.Second,
		ReconnectFactor:         2.5,
		ReconnectJitter:         true,
		MaxPendingEnvelops:      1024,
		MaxTotalPendingEnvelops: 16384,
		MaxConcurrentDials:      64,
		MaxPendingDials:         1024,
		ReceiveCapacity:         8192,
		ReceiveMaxBytes:         64 << 20,
		ReceiveActorCapacity:    256,
		ReceiveActorMaxBytes:    8 << 20,
		ReadTimeout:             30 * time.Second,
		HeartbeatInterval:       10 * time.Second, // 默认启用心跳，避免空闲连接读超时
		StopTimeout:             10 * time.Minute,
		DecodeLimits:            DefaultDecodeLimits(),
	}
	for _, opt := range opts {
		opt(options)
	}
	return *options
}

// ActorSystemRemotingOptions 封装了 ActorSystem 远程通信组件在运行时的选项参数。
// 新增远程相关的可扩展参数时，建议集中在本结构体内按需扩展，以实现更好的向前兼容和配置集中管理。
type ActorSystemRemotingOptions struct {
	// Observation 由系统观测配置注入，不持有外部导出回调。
	Observation *observability.Observer
	// ConnectionsPerAddress 每个远程节点的业务物理通道数，默认 4，最多 16；双方配置须一致。
	// 控制通信另有一条按需连接；启动后不可修改，同一发送方与目标路径对稳定分流。
	ConnectionsPerAddress int

	// ReceiveCapacity 与 ReceiveMaxBytes 限制本系统框架邮箱中尚未结束回调的远程业务信封。
	// 字节按线上编码负载计量，不是解码对象或进程堆上限；非正值使用默认 8192 条、64 MiB。
	ReceiveCapacity int
	ReceiveMaxBytes int
	// ReceiveActorCapacity 与 ReceiveActorMaxBytes 限制单个框架邮箱的远程业务积压。
	// 非正值使用默认 256 条、8 MiB；本地消息、Stash、异步业务与自定义邮箱另行限制。
	ReceiveActorCapacity int
	ReceiveActorMaxBytes int

	// ReconnectLimit 用于配置首次连接失败后的重试次数；0 表示不重试。
	ReconnectLimit int

	// ReconnectInitialDelay 用于配置远程连接的重试初始延迟时间。
	ReconnectInitialDelay time.Duration

	// ReconnectMaxDelay 用于配置远程连接的重试最大延迟时间。
	ReconnectMaxDelay time.Duration

	// ReconnectFactor 用于配置远程连接的重试退避因子；1 表示固定间隔。
	ReconnectFactor float64

	// ReconnectJitter 启用时，在当前退避间隔的 50% 到 100% 之间随机选择延迟。
	ReconnectJitter bool

	// MaxPendingEnvelops 单个远程地址未完成写入的信封数，入邮箱前检查；非正值使用默认值 1024。
	MaxPendingEnvelops int

	// MaxTotalPendingEnvelops 单个系统未完成写入的远程信封总数；非正值使用默认值 16384。
	MaxTotalPendingEnvelops int

	// MaxConcurrentDials 单个系统同时执行的出站拨号与握手数量；非正值使用默认值 64。
	MaxConcurrentDials int

	// MaxPendingDials 单个系统等待出站拨号名额的地址数量；非正值使用默认值 1024。
	MaxPendingDials int

	// DecodeLimits 限制单个远程信封的解码资源，零字段使用默认预算。
	DecodeLimits DecodeLimits

	// ReadTimeout 读超时时长，用于 SetReadDeadline；每次成功读完整帧后刷新。
	ReadTimeout time.Duration

	// HeartbeatInterval 心跳发送间隔；为 0 时不发送心跳。默认 10s，保证空闲连接在 ReadTimeout 内能收到心跳。
	HeartbeatInterval time.Duration

	// TLSConfig 非空时，入站与出站均使用 TLS；Certificates 为节点证书，RootCAs 验证服务端。
	// ClientCAs 和 ClientAuth 控制入站客户端认证；未指定 ServerName 时按目标地址校验。
	// 启动后不得修改配置及其引用的证书和证书池。
	TLSConfig *tls.Config

	// StopTimeout 停止超时时间，用于配置远程通信组件的停止超时时间。
	StopTimeout time.Duration
}

// WithActorSystemRemotingConnectionsPerAddress 配置每节点业务连接数；有效范围为 1 到 16。
func WithActorSystemRemotingConnectionsPerAddress(count int) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if count >= 1 && count <= 16 {
			opts.ConnectionsPerAddress = count
		}
	}
}

// WithActorSystemRemotingOptions 返回一个 ActorSystemOption，用于批量配置 ActorSystem 远程通信的高级选项。
//
// 用法说明：
//   - 首个参数为一个 ActorSystemRemotingOptions 结构体，用于初始化远程选项的默认值；
//   - 其余可变参数为 ActorSystemRemotingOption 函数，可链式定制具体配置；
//   - 推荐通过该方法集中配置重连、解码预算、心跳和超时。
//
// 典型用法：
//
//	WithActorSystemRemotingOptions(
//	    NewActorSystemRemotingOptions(),
//	    WithActorSystemRemotingDecodeLimits(DecodeLimits{MaxAllocationBytes: 16 << 20}),
//	)
//
// 参数：
//   - options:            远程通信选项的初始配置。
//   - opts ...ActorSystemRemotingOption: 可选参数，链式扩展远程通信选项。
//
// 返回值：
//   - ActorSystemOption:  可传给 NewActorSystem 或其它配置参数的 Option 函数。
func WithActorSystemRemotingOptions(options ActorSystemRemotingOptions, opts ...ActorSystemRemotingOption) ActorSystemOption {
	return func(o *ActorSystemOptions) {
		o.RemotingOptions = &options
		for _, opt := range opts {
			opt(o.RemotingOptions)
		}
	}
}

// WithActorSystemRemotingOption 返回一个 ActorSystemOption，用于批量配置 ActorSystem 远程通信相关选项。
//
// 用法说明：
//   - 支持传入多个 ActorSystemRemotingOption，实现远程相关配置的链式定制。
//   - 该方法不会覆盖已设置的 RemotingOptions 结构体，仅对现有字段进行增量更新。
//
// 参数：
//   - opts ...ActorSystemRemotingOption: 远程通信配置项。
//
// 返回值：
//   - ActorSystemOption: 可传给 NewActorSystem 或其它配置参数的 Option 函数。
func WithActorSystemRemotingOption(opts ...ActorSystemRemotingOption) ActorSystemOption {
	return func(o *ActorSystemOptions) {
		for _, opt := range opts {
			opt(o.RemotingOptions)
		}
	}
}

// WithActorSystemRemotingReconnectLimit 返回一个 ActorSystemRemotingOption，用于配置远程连接的重试次数。
//
// 参数：
//   - limit: 首次连接失败后的重试次数；0 表示不重试，负值忽略。
func WithActorSystemRemotingReconnectLimit(limit int) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if limit >= 0 {
			opts.ReconnectLimit = limit
		}
	}
}

// WithActorSystemRemotingReconnectInitialDelay 返回一个 ActorSystemRemotingOption，用于配置远程连接的重试初始延迟时间。
//
// 参数：
//   - delay: 初始延迟时间；大于 0 时生效。
func WithActorSystemRemotingReconnectInitialDelay(delay time.Duration) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if delay > 0 {
			opts.ReconnectInitialDelay = delay
		}
	}
}

// WithActorSystemRemotingReconnectMaxDelay 返回一个 ActorSystemRemotingOption，用于配置远程连接的重试最大延迟时间。
//
// 参数：
//   - delay: 最大延迟时间；大于 0 时生效。
func WithActorSystemRemotingReconnectMaxDelay(delay time.Duration) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if delay > 0 {
			opts.ReconnectMaxDelay = delay
		}
	}
}

// WithActorSystemRemotingReconnectFactor 返回一个 ActorSystemRemotingOption，用于配置远程连接的重试退避因子。
//
// 参数：
//   - factor: 有限且不小于 1 时生效；1 表示固定间隔，通常取 2.0 等值实现指数退避。
func WithActorSystemRemotingReconnectFactor(factor float64) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if factor >= 1 && !math.IsInf(factor, 0) {
			opts.ReconnectFactor = factor
		}
	}
}

// WithActorSystemRemotingReconnectJitter 返回一个 ActorSystemRemotingOption，用于配置远程连接的重试退避是否启用抖动。
//
// 参数：
//   - jitter: 是否启用抖动，用于缓解重连雷群效应。
func WithActorSystemRemotingReconnectJitter(jitter bool) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		opts.ReconnectJitter = jitter
	}
}

// WithActorSystemRemotingReconnect 返回一个 ActorSystemRemotingOption，用于批量配置远程连接的重试策略。
//
// 参数：
//   - limit: 首次连接失败后的重试次数；0 表示不重试，负值忽略。
//   - initialDelay: 初始延迟时间。
//   - maxDelay: 最大延迟时间。
//   - factor: 有限且不小于 1 的退避因子；1 表示固定间隔。
//   - jitter: 是否启用抖动。
func WithActorSystemRemotingReconnect(limit int, initialDelay, maxDelay time.Duration, factor float64, jitter bool) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if limit >= 0 {
			opts.ReconnectLimit = limit
		}
		if initialDelay > 0 {
			opts.ReconnectInitialDelay = initialDelay
		}
		if maxDelay > 0 {
			opts.ReconnectMaxDelay = maxDelay
		}
		if factor >= 1 && !math.IsInf(factor, 0) {
			opts.ReconnectFactor = factor
		}
		opts.ReconnectJitter = jitter
	}
}

// WithActorSystemRemotingMaxPendingEnvelops 返回一个 ActorSystemRemotingOption，用于配置单远程地址的最大待发送信封数。
func WithActorSystemRemotingMaxPendingEnvelops(limit int) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if limit > 0 {
			opts.MaxPendingEnvelops = limit
		}
	}
}

// WithActorSystemRemotingMaxTotalPendingEnvelops 返回一个 ActorSystemRemotingOption，用于配置系统级待发送远程信封总数。
func WithActorSystemRemotingMaxTotalPendingEnvelops(limit int) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if limit > 0 {
			opts.MaxTotalPendingEnvelops = limit
		}
	}
}

// WithActorSystemRemotingDecodeLimits 返回一个 ActorSystemRemotingOption，用于配置单个远程信封的解码预算。
func WithActorSystemRemotingDecodeLimits(limits DecodeLimits) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		opts.DecodeLimits = limits
	}
}

// WithActorSystemRemotingMaxConcurrentDials 返回一个 ActorSystemRemotingOption，用于配置系统级出站拨号与握手并发上限。
func WithActorSystemRemotingMaxConcurrentDials(limit int) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if limit > 0 {
			opts.MaxConcurrentDials = limit
		}
	}
}

// WithActorSystemRemotingMaxPendingDials 返回一个 ActorSystemRemotingOption，用于配置系统级等待拨号名额的地址数上限。
func WithActorSystemRemotingMaxPendingDials(limit int) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if limit > 0 {
			opts.MaxPendingDials = limit
		}
	}
}

// WithActorSystemRemotingReadTimeout 返回一个 ActorSystemRemotingOption，用于配置读超时时长。
func WithActorSystemRemotingReadTimeout(d time.Duration) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		if d > 0 {
			opts.ReadTimeout = d
		}
	}
}

// WithActorSystemRemotingHeartbeatInterval 返回一个 ActorSystemRemotingOption，用于配置心跳发送间隔；为 0 时不发送。
func WithActorSystemRemotingHeartbeatInterval(interval time.Duration) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		opts.HeartbeatInterval = interval
	}
}

// WithActorSystemRemotingTLSConfig 返回一个 ActorSystemRemotingOption，统一配置入站与出站 TLS。
// RootCAs 验证远端服务端；需要 mTLS 时设置 ClientCAs 和 ClientAuth，节点证书需支持相应认证用途。
func WithActorSystemRemotingTLSConfig(cfg *tls.Config) ActorSystemRemotingOption {
	return func(opts *ActorSystemRemotingOptions) {
		opts.TLSConfig = cfg
	}
}
