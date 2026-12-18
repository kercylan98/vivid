package vivid

import (
	"maps"
	"slices"

	"github.com/kercylan98/vivid/internal/utils"
)

// ClusterShardOptions 声明固定逻辑分片的初始副本及地域约束；副本角色可通过运维工具变更。
type ClusterShardOptions struct {
	Voters            []uint64 // 初始投票副本，编号来自统一协调成员表
	Learners          []uint64 // 初始非投票副本
	PrimaryDataCenter string   // 非空时，该地域须拥有投票多数
	MinDataCenters    int      // 投票副本至少覆盖的地域数，0 不额外限制
}

// ClusterShardingOptions 将业务状态分布到多个独立 Raft 组，逻辑分片数创建后固定。
// NodeID/Path/Create/Bootstraps 仅描述本地托管，不属于全群目录；零 NodeID 表示只调用。
type ClusterShardingOptions struct {
	Shards      []ClusterShardOptions
	DataCenters map[uint64]string                 // 初始成员地域；后续成员通过运维登记地域
	NodeID      uint64                            // 当前进程托管的稳定成员编号
	Path        string                            // 各片 WAL 的父目录
	Create      bool                              // 仅首次创建；恢复不得自动补建丢失副本
	Bootstraps  map[uint32]*CoordinationBootstrap // 新 Learner 首次启动的逐片凭据
}

func cloneShardingOptions(o *ClusterShardingOptions) *ClusterShardingOptions {
	if o == nil {
		return nil
	}
	copy := *o
	copy.Shards = slices.Clone(o.Shards)
	for i := range copy.Shards {
		copy.Shards[i].Voters = slices.Clone(o.Shards[i].Voters)
		copy.Shards[i].Learners = slices.Clone(o.Shards[i].Learners)
	}
	copy.DataCenters = maps.Clone(o.DataCenters)
	copy.Bootstraps = maps.Clone(o.Bootstraps)
	for id, bootstrap := range copy.Bootstraps {
		if bootstrap != nil {
			value := *bootstrap
			copy.Bootstraps[id] = &value
		}
	}
	return &copy
}

// WithActorSystemClusterSharding 配置业务分片与本地副本托管，复制调用方声明。
func WithActorSystemClusterSharding(options ClusterShardingOptions) ActorSystemClusterOption {
	snapshot := cloneShardingOptions(&options)
	return func(o *ActorSystemClusterOptions) { o.Sharding = cloneShardingOptions(snapshot) }
}

func (o *ClusterShardingOptions) validate(cluster *ActorSystemClusterOptions) error {
	if o == nil {
		return nil
	}
	if len(o.Shards) == 0 || len(o.Shards) > 256 || (o.NodeID == 0) != (o.Path == "") || o.NodeID == 0 && len(o.Bootstraps) != 0 {
		return ErrorIllegalArgument.WithMessage("sharding requires 1 to 256 shards and a complete local node identity")
	}
	for id, dc := range o.DataCenters {
		if id == 0 || !utils.IsValidClusterLabel(dc) {
			return ErrorIllegalArgument.WithMessage("invalid shard member data center")
		}
	}
	if o.NodeID != 0 && cluster.DataCenter != "" && o.DataCenters[o.NodeID] != "" && o.DataCenters[o.NodeID] != cluster.DataCenter {
		return ErrorIllegalArgument.WithMessage("local data center differs from the shard member declaration")
	}
	for index, shard := range o.Shards {
		seen := make(map[uint64]bool)
		if len(shard.Voters) == 0 || len(shard.Voters)+len(shard.Learners) > 256 {
			return ErrorIllegalArgument.WithMessage("invalid shard replica count")
		}
		for _, id := range slices.Concat(shard.Voters, shard.Learners) {
			if id == 0 || seen[id] || cluster.CoordinationMembers[id] == "" {
				return ErrorIllegalArgument.WithMessage("shard replicas require distinct registered IDs")
			}
			seen[id] = true
		}
		if err := shard.ValidatePlacement(o.DataCenters, shard.Voters); err != nil {
			return err
		}
		if bootstrap := o.Bootstraps[uint32(index)]; bootstrap != nil {
			if seen[o.NodeID] || bootstrap.NodeID != o.NodeID || bootstrap.Revision == 0 || bootstrap.Digest == [32]byte{} {
				return ErrorIllegalArgument.WithMessage("invalid shard bootstrap identity")
			}
			if _, ok := utils.NormalizeRemoteAddress(bootstrap.Address); !ok {
				return ErrorIllegalArgument.WithMessage("invalid shard bootstrap address")
			}
			if bootstrap.DataCenter != "" && (!utils.IsValidClusterLabel(bootstrap.DataCenter) || bootstrap.DataCenter != cluster.DataCenter) || o.DataCenters[o.NodeID] != "" && o.DataCenters[o.NodeID] != bootstrap.DataCenter {
				return ErrorIllegalArgument.WithMessage("local data center differs from the shard bootstrap identity")
			}
		}
	}
	for id, bootstrap := range o.Bootstraps {
		if int(id) >= len(o.Shards) || bootstrap == nil {
			return ErrorIllegalArgument.WithMessage("invalid shard bootstrap selection")
		}
	}
	return nil
}

// ValidatePlacement 核对目标投票副本的稳定地域声明，不从 Gossip 视图推导写入资格。
func (o ClusterShardOptions) ValidatePlacement(dataCenters map[uint64]string, voters []uint64) error {
	if len(voters) == 0 || o.MinDataCenters < 0 || o.PrimaryDataCenter != "" && !utils.IsValidClusterLabel(o.PrimaryDataCenter) {
		return ErrorIllegalArgument.WithMessage("invalid shard placement")
	}
	regions := make(map[string]bool)
	primary := 0
	for _, id := range voters {
		dc := dataCenters[id]
		if (o.MinDataCenters > 0 || o.PrimaryDataCenter != "") && dc == "" {
			return ErrorIllegalArgument.WithMessage("shard voter has no declared data center")
		}
		if dc != "" {
			regions[dc] = true
		}
		if dc == o.PrimaryDataCenter {
			primary++
		}
	}
	if len(regions) < o.MinDataCenters || o.PrimaryDataCenter != "" && primary < len(voters)/2+1 {
		return ErrorIllegalArgument.WithMessage("shard voter placement violates the declared region policy")
	}
	return nil
}
