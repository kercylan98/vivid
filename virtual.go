package vivid

import "time"

// VirtualActorActivation 是当前虚拟激活的值副本，可独立保存，不表示仍持有归属。
// Generation 仅在相同 Group 的未回退分片历史内比较，不能跨删除重建的协调存储使用。
type VirtualActorActivation struct {
	Kind        string   // 逻辑种类
	Name        string   // 逻辑名称，不是物理 Actor 名称
	ClusterName string   // 未启用集群路由时为空
	Group       [32]byte // 绑定分片及存储历史；Generation 仅在同一 Group 内比较。
	Generation  uint64   // 取得归属的已提交代次；本地模式为 0，不能用于跨节点写入隔离
}

// VirtualActorOwnership 是一次一致性查询得到的归属快照，不代表所有者仍存活或允许接管。
// Exists 为 false 时没有归属；快照不会随远端变化，撤销须比较完整快照及其代次。
type VirtualActorOwnership struct {
	VirtualActorActivation
	Exists          bool
	OwnerAddress    string
	OwnerInstanceID [16]byte // 区分同地址的不同托管会话，不用于判断新旧
}

// VirtualActorProvider 按逻辑身份创建虚拟 Actor；首次激活、钝化后激活及重启均调用此接口。
// 不同身份可以并行初始化，返回值必须是有效的非 nil Actor。
type VirtualActorProvider interface {
	Provide(kind, name string) Actor
}

// StatefulVirtualActor 在集群激活和监督重启时恢复最近一次提交的快照，失败时不接收消息。
// 首次激活时 data 为 nil，save 仅供当前实例串行处理消息时使用。
type StatefulVirtualActor interface {
	Actor
	OnRestoreVirtualState(data []byte, save VirtualStateSaver) error
}

// VirtualStateSaver 同步提交当前逻辑身份的完整快照，默认最多 64 KiB，可由集群存储策略调整。
// 返回 ErrorVirtualOutcomeUnknown 时写入可能已经生效，应重新激活并核对业务结果。
type VirtualStateSaver func(data []byte) error

// VirtualActorProviderFN 以函数实现 VirtualActorProvider。
type VirtualActorProviderFN func(kind, name string) Actor

func (fn VirtualActorProviderFN) Provide(kind, name string) Actor { return fn(kind, name) }

// VirtualActorOptions 配置本系统内的按需激活与空闲钝化。
type VirtualActorOptions struct {
	IdleTimeout           time.Duration // 空闲钝化时间；0 使用 10 分钟，负值关闭自动钝化
	ActivationConcurrency int           // 初始化与入队复核共用上限，执行复核另用同值上限；0 使用 16
	PendingMessageLimit   int           // 等待激活或钝化结束的消息总上限；0 使用 4096
	ActivationLimit       int           // 本系统保留的逻辑身份登记上限；0 使用 65536
}

// WithActorSystemVirtualActorOptions 配置虚拟 Actor；负数并发、等待或身份登记上限在 Start 时返回错误。
func WithActorSystemVirtualActorOptions(options VirtualActorOptions) ActorSystemOption {
	return func(opts *ActorSystemOptions) {
		opts.VirtualActorOptions = options
	}
}
