package vivid

// Cluster 提供当前系统的虚拟 Actor、强一致存储与业务 Topic 入口，生命周期由 ActorSystem 管理。
// 加入结果和成员视图属于 clusteradmin 诊断能力。
type Cluster interface {
	// Topic 返回集群业务主题句柄，共用现有集群名称、成员发现和传输。
	Topic(name string) Topic

	// Store 返回业务命名空间句柄；名称为 1–128 字节有效 UTF-8，键为 1–768 字节。
	// 无效名称在操作时返回 ErrorIllegalArgument；需配置协调成员，不要求启用虚拟路由。
	Store(namespace string) ClusterStore

	// VirtualRef 创建以 kind、name 标识的逻辑引用，首次投递时按需激活。
	// 未配置集群虚拟路由时仅在发送系统本地激活，启用后按集群归属路由。
	// 业务状态恢复与外部写入隔离由业务实现。
	VirtualRef(kind, name string) ActorRef

	// VirtualCalls 为一个虚拟身份创建独立的有界调用流；调用方应复用该句柄。
	// 并发 Call 按实际接纳顺序处理，未知结果或显式 Close 后不可重新打开。
	VirtualCalls(kind, name string, options ...VirtualCallOptions) (VirtualCallStream, error)
}
