package clusteradmin

import (
	"context"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/actor"
	"github.com/kercylan98/vivid/internal/clusterstore"
)

type ShardDescriptor = actor.ShardDescriptor
type ShardReplica = actor.ShardReplica
type ShardCheck = actor.ShardCheck
type ShardObservation = clusterstore.ShardObservation
type ShardCapacity = clusterstore.ShardCapacity
type ShardReplicaProgress = clusterstore.ShardReplicaProgress
type ShardRequests = clusterstore.ShardRequests
type ShardRequestMetrics = clusterstore.ShardRequestMetrics

// Shards 返回独立的初始目录声明，运行期角色与进度通过各副本 Observe 查询。
func (c *Client) Shards() ([]ShardDescriptor, error) { return c.management.Shards() }

// LocateActor 只按当前固定映射定位，不激活 Actor，也不读取业务状态。
func (c *Client) LocateActor(kind, name string) (ShardDescriptor, error) {
	return c.management.LocateActor(kind, name)
}

// LocateStore 只按命名空间与键定位，不读取值或改变版本。
func (c *Client) LocateStore(namespace, key string) (ShardDescriptor, error) {
	return c.management.LocateStore(namespace, key)
}

// Observe 查询本地安全完成点的容量、复制进度和请求样本；后台操作未交接时可能超时。
// 样本不是多数派可用性证明，副本 Match 只在 MatchKnown 时有意义。
func (c *Client) Observe(timeout ...time.Duration) vivid.Future[ShardObservation] {
	return c.management.Observe(timeout...)
}

// Check 独立执行一次有界多数派读取；结果不能作为后续写入或接管授权。
func (c *Client) Check(ctx context.Context) (ShardCheck, error) { return c.management.Check(ctx) }
