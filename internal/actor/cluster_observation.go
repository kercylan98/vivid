package actor

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
)

// ShardDescriptor 固定初始声明，不把启动成员表冒充运行期配置。
type ShardDescriptor struct {
	ID                uint32
	Group             string
	PrimaryDataCenter string
	MinDataCenters    int
	InitialReplicas   []ShardReplica
	Local             bool
}

type ShardReplica struct {
	ID                  uint64
	Address, DataCenter string
	Voter               bool
}

type ShardCheck struct {
	Group     string
	State     string // available/unavailable/unknown，只表示本次多数派读取结果。
	CheckedAt time.Time
	Term      uint64
	Index     uint64
	Error     string
}

// Shards 不联络网络，也不要求本节点托管副本；返回的切片与配置互不别名。
func (c *ClusterManagement) Shards() ([]ShardDescriptor, error) {
	o := c.system.options.ClusterOptions
	if o == nil || o.Sharding == nil {
		return nil, nil
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	result := make([]ShardDescriptor, 0, len(o.Sharding.Shards))
	for id, shard := range o.Sharding.Shards {
		config := coordinationShardConfig(o, uint32(id), shard.Voters[0])
		group, err := clusterstore.RaftControlGroup(config)
		if err != nil {
			return nil, err
		}
		description := ShardDescriptor{ID: uint32(id), Group: hex.EncodeToString(group[:]), PrimaryDataCenter: shard.PrimaryDataCenter, MinDataCenters: shard.MinDataCenters,
			Local: o.Sharding.NodeID != 0 && (slices.Contains(shard.Voters, o.Sharding.NodeID) || slices.Contains(shard.Learners, o.Sharding.NodeID) || o.Sharding.Bootstraps[uint32(id)] != nil)}
		for _, node := range slices.Concat(shard.Voters, shard.Learners) {
			description.InitialReplicas = append(description.InitialReplicas, ShardReplica{ID: node, Address: o.CoordinationMembers[node], DataCenter: o.Sharding.DataCenters[node], Voter: slices.Contains(shard.Voters, node)})
		}
		result = append(result, description)
	}
	return result, nil
}

func (c *ClusterManagement) locate(domain, first, second string) (ShardDescriptor, error) {
	shards, err := c.Shards()
	if err != nil {
		return ShardDescriptor{}, err
	}
	if len(shards) == 0 {
		return ShardDescriptor{}, vivid.ErrorCoordinationNotEnabled
	}
	return shards[logicalShard(len(shards), domain, first, second)], nil
}

func (c *ClusterManagement) LocateActor(kind, name string) (ShardDescriptor, error) {
	if _, err := clusterstore.VirtualOwnershipKey(kind, name); err != nil {
		return ShardDescriptor{}, vivid.ErrorIllegalArgument.With(err)
	}
	return c.locate("actor", kind, name)
}

func (c *ClusterManagement) LocateStore(namespace, key string) (ShardDescriptor, error) {
	if _, err := clusterstore.BusinessKey(namespace, key); err != nil {
		return ShardDescriptor{}, vivid.ErrorIllegalArgument.With(err)
	}
	return c.locate("store", namespace, key)
}

// Observe 排队到本地状态安全边界，不读取后台持久化尚未交接的状态。
func (c *ClusterManagement) Observe(timeout ...time.Duration) vivid.Future[clusterstore.ShardObservation] {
	ref, err := c.target()
	if err != nil {
		return future.NewFutureFail[clusterstore.ShardObservation](err)
	}
	return vivid.NewTypedFuture[vivid.Message, clusterstore.ShardObservation](c.system.Ask(ref, clusterstore.RaftObservationRequest{}, timeout...))
}

// Check 使用既有业务客户端完成一次真实多数派读取，不缓存为租约或后续写入授权。
// 纯调用节点也可执行；取消仅结束此次诊断，不停止集群或创建会话。
func (c *ClusterManagement) Check(ctx context.Context) (ShardCheck, error) {
	result := ShardCheck{State: "unknown", CheckedAt: time.Now()}
	fail := func(err error) (ShardCheck, error) {
		result.Error = err.Error()
		result.CheckedAt = time.Now()
		return result, err
	}
	if ctx == nil {
		return fail(vivid.ErrorIllegalArgument)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	s := c.system
	s.statusLock.Lock()
	state := s.status
	s.statusLock.Unlock()
	if state == ready || state == starting {
		return fail(vivid.ErrorActorSystemNotStarted)
	}
	if state == stopping || state == stop {
		return fail(vivid.ErrorActorSystemStopped)
	}
	var client *raftControlClient
	if c.shard != nil && int(*c.shard) < len(s.cluster.stores) {
		client = s.cluster.stores[*c.shard]
	} else if c.shard == nil {
		// 未选择分片时仅检查原控制组，不能把业务分片零号当作全局状态。
		o := s.options.ClusterOptions
		if o != nil && len(o.CoordinationMembers) != 0 {
			config := coordinationInitialConfig(o, 0)
			config.NodeID = config.Voters[0]
			routes := make(map[uint64]vivid.ActorRef)
			for _, id := range slices.Concat(config.Voters, config.Learners) {
				routes[id], _ = NewRef(o.CoordinationMembers[id], "/"+coordinationActorName)
			}
			var err error
			client, err = newRaftControlClient(s, config, routes)
			if err != nil {
				return fail(err)
			}
		}
	}
	if client == nil {
		return fail(vivid.ErrorCoordinationNotEnabled)
	}
	result.Group = hex.EncodeToString(client.group[:])
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.options.Context, cancel)
	defer stop()
	response, err := client.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "vivid-observation")
	if err == nil {
		record := response.Record()
		err = record.Err
		result.Term, result.Index = record.Term, record.Index
	}
	result.CheckedAt = time.Now()
	if err != nil {
		result.State = "unavailable"
		if errors.Is(err, context.Canceled) || s.requestsStopped() {
			result.State = "unknown"
		}
		return fail(err)
	}
	result.State = "available"
	return result, nil
}
