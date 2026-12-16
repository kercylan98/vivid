package vivid

import "time"

// Cluster 提供当前系统的成员发现和虚拟 Actor 使用入口，生命周期由 ActorSystem 管理。
// 接口可并发使用；成员快照和初始加入结果不代表持续健康或多数派授权。
type Cluster interface {
	// Ready 等待本次启动的初始加入结果，省略或非正超时等待至结果完成或系统停止。
	// 正超时或关闭 Future 只结束当前等待，不取消加入。
	Ready(timeout ...time.Duration) Future[ClusterJoinResult]

	// Snapshot 查询本地成员及可达性观察，不探测远端；等待规则与 Ask 相同。
	Snapshot(timeout ...time.Duration) Future[ClusterSnapshot]

	// VirtualRef 创建以 kind、name 标识的逻辑引用，首次投递时按需激活。
	// 未配置集群虚拟路由时仅在发送系统本地激活，启用后按集群归属路由。
	// 业务状态恢复与外部写入隔离由业务实现。
	VirtualRef(kind, name string) ActorRef
}
