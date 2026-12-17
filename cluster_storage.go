package vivid

// ClusterStorageOptions 配置集群共享存储及虚拟 Actor 状态的保护额度。
// 所有副本、业务节点和新增成员须使用相同声明；创建后不能修改原存储历史的策略。
// 零字段使用默认值，额度不代表经过验收的容量或实际堆内存上限。
type ClusterStorageOptions struct {
	Bytes           int // 共享存储键值累计字节，默认 16 MiB，最多 128 MiB
	Entries         int // 全部命名空间记录数，默认 32768，最多 1048576
	ValueBytes      int // 单值字节，默认及最多 1 MiB，受传输协议限制
	ActorStateBytes int // 单份虚拟 Actor 业务状态，默认 64 KiB，最多 1 MiB - 24 字节
}

// Effective 返回补齐默认值的独立策略，不修改调用方。
func (o ClusterStorageOptions) Effective() ClusterStorageOptions {
	if o.Bytes == 0 {
		o.Bytes = 16 << 20
	}
	if o.Entries == 0 {
		o.Entries = 1 << 15
	}
	if o.ValueBytes == 0 {
		o.ValueBytes = 1 << 20
	}
	if o.ActorStateBytes == 0 {
		o.ActorStateBytes = 64 << 10
	}
	return o
}

func (o ClusterStorageOptions) Validate() error {
	o = o.Effective()
	if o.Bytes < 1 || o.Bytes > 128<<20 || o.Entries < 1 || o.Entries > 1<<20 || o.ValueBytes < 1 || o.ValueBytes > 1<<20 || o.ActorStateBytes < 1 || o.ActorStateBytes > (1<<20)-24 {
		return ErrorIllegalArgument.WithMessage("invalid cluster storage limits")
	}
	return nil
}

// WithActorSystemClusterStorage 固定同一集群的存储策略；未指定字段沿用默认值。
func WithActorSystemClusterStorage(options ClusterStorageOptions) ActorSystemClusterOption {
	return func(o *ActorSystemClusterOptions) { o.Storage = options.Effective() }
}
