package vivid

import "context"

// ClusterStore 提供命名空间内的强一致 KV 操作，可并发使用，句柄可在系统启动前取得。
// 无期限的 Context 使用 5 秒总预算；取消或超时不撤销已提交或在途的写入。
// 方法同步等待，不提供跨键事务；命名空间隔离键名，不提供租户认证。
type ClusterStore interface {
	// Get 返回独立值副本，不存在时 Exists 为 false，不返回 ErrorNotFound。
	Get(ctx context.Context, key string) (ClusterStoreRecord, error)
	// Create 仅在键不存在时创建，成功返回新版本；已存在返回 ErrorClusterStoreConflict。
	Create(ctx context.Context, key string, value []byte) (uint64, error)
	// CompareAndSwap 仅在当前版本与非零 revision 相同时更新，成功返回新版本。
	CompareAndSwap(ctx context.Context, key string, revision uint64, value []byte) (uint64, error)
	// Delete 仅在当前版本与非零 revision 相同时删除，不存在或版本不符返回冲突。
	Delete(ctx context.Context, key string, revision uint64) error
}

// ClusterStoreRecord 是本次一致性读取的值副本，版本仅在同一未回退的存储历史内比较。
// 删除后重建取得新版本；读取结果不提供后续写入授权。
type ClusterStoreRecord struct {
	Value    []byte
	Revision uint64
	Exists   bool
}
