package vivid

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// ClusterStore 提供命名空间内的集群共享存储，可并发使用，句柄可在系统启动前取得。
// 无期限的 Context 使用 5 秒总预算；取消或超时不撤销已提交或在途的写入。
// 方法同步等待，不提供跨键事务；命名空间隔离键名，不提供租户认证。
type ClusterStore interface {
	// Get 返回独立值副本，不存在时 Exists 为 false，不返回 ErrorNotFound。
	Get(ctx context.Context, key string) (ClusterStoreRecord, error)
	// Create 仅在键不存在时创建，成功返回新版本；已存在返回 ErrorClusterStoreConflict。
	Create(ctx context.Context, key string, value []byte) (ClusterStoreRevision, error)
	// CompareAndSwap 仅在当前版本与非零 revision 相同时更新，成功返回新版本。
	CompareAndSwap(ctx context.Context, key string, revision ClusterStoreRevision, value []byte) (ClusterStoreRevision, error)
	// Delete 仅在当前版本与非零 revision 相同时删除，不存在或版本不符返回冲突。
	Delete(ctx context.Context, key string, revision ClusterStoreRevision) error
}

// ClusterStoreRevision 绑定不可变的共识组历史与写入位置；作为整体原样传回条件操作。
// 不同分片或灾备新组的位置可能相同，不能单独比较 Index，也不能跨组使用旧版本。
type ClusterStoreRevision struct {
	Group [32]byte
	Index uint64
}

// String 返回可保存或经文本协议传递的完整版本，零值表示不存在。
func (r ClusterStoreRevision) String() string {
	if r == (ClusterStoreRevision{}) {
		return ""
	}
	return hex.EncodeToString(r.Group[:]) + ":" + strconv.FormatUint(r.Index, 10)
}

func (r ClusterStoreRevision) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

func (r *ClusterStoreRevision) UnmarshalText(data []byte) error {
	if len(data) == 0 {
		*r = ClusterStoreRevision{}
		return nil
	}
	group, position, ok := strings.Cut(string(data), ":")
	index, err := strconv.ParseUint(position, 10, 64)
	decoded, decodeErr := hex.DecodeString(group)
	if !ok || err != nil || decodeErr != nil || len(decoded) != 32 || index == 0 {
		return fmt.Errorf("invalid cluster store revision")
	}
	var revision ClusterStoreRevision
	copy(revision.Group[:], decoded)
	if revision.Group == [32]byte{} {
		return fmt.Errorf("invalid cluster store revision")
	}
	revision.Index = index
	if revision.String() != string(data) {
		return fmt.Errorf("invalid cluster store revision")
	}
	*r = revision
	return nil
}

// ClusterStoreRecord 是本次一致性读取的值副本，版本仅在同一未回退的存储历史内比较。
// 删除后重建取得新版本；读取结果不提供后续写入授权。
type ClusterStoreRecord struct {
	Value    []byte
	Revision ClusterStoreRevision
	Exists   bool
}
