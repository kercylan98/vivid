package vivid

// Cluster 提供当前系统的强一致存储与业务 Topic 入口，生命周期由 ActorSystem 管理。
// 加入结果和成员视图属于 clusteradmin 诊断能力。
type Cluster interface {
	// Topic 返回集群业务主题句柄，共用现有集群名称、成员发现和传输。
	Topic(name string) Topic

	// Store 返回业务命名空间句柄；名称为 1–128 字节有效 UTF-8，键为 1–768 字节。
	// 无效名称在操作时返回 ErrorIllegalArgument；需配置协调成员，无需注册虚拟 Actor。
	Store(namespace string) ClusterStore
}
