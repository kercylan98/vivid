package vivid

// Cluster 提供当前系统的虚拟 Actor 使用入口，生命周期由 ActorSystem 管理。
// 普通业务只需取得逻辑引用；加入结果和成员视图属于 clusteradmin 诊断能力。
type Cluster interface {
	// VirtualRef 创建以 kind、name 标识的逻辑引用，首次投递时按需激活。
	// 未配置集群虚拟路由时仅在发送系统本地激活，启用后按集群归属路由。
	// 业务状态恢复与外部写入隔离由业务实现。
	VirtualRef(kind, name string) ActorRef
}
