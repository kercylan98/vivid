package vivid

import (
	"time"

	"github.com/kercylan98/vivid/internal/utils"
)

// ClusterCoordinationOptions 配置本集群在当前系统托管的协调节点。
// NodeID 必须存在于集群 CoordinationMembers，跨重启保持稳定；各节点使用独立 WAL。
type ClusterCoordinationOptions struct {
	NodeID            uint64        // 本节点稳定编号，非零，必须存在于集群 CoordinationMembers
	Path              string        // 本节点 WAL 路径，父目录须已存在
	Create            bool          // true 仅用于首次创建；false 恢复已有数据，缺失时报错
	HeartbeatInterval time.Duration // 心跳与驱动周期，0 使用 100ms
	ElectionMin       time.Duration // 最短竞选等待，0 使用 1s，至少为心跳周期的三倍
	ElectionMax       time.Duration // 最长竞选等待，0 使用 2s，须大于 ElectionMin
}

func cloneCoordinationOptions(options *ClusterCoordinationOptions) *ClusterCoordinationOptions {
	if options == nil {
		return nil
	}
	copy := *options
	if copy.HeartbeatInterval == 0 {
		copy.HeartbeatInterval = 100 * time.Millisecond
	}
	if copy.ElectionMin == 0 {
		copy.ElectionMin = time.Second
	}
	if copy.ElectionMax == 0 {
		copy.ElectionMax = 2 * time.Second
	}
	return &copy
}

// Validate 校验本节点参数与时序，不修改配置、不创建存储；成员关系由集群配置校验。
func (o *ClusterCoordinationOptions) Validate() error {
	if o == nil {
		return ErrorIllegalArgument.WithMessage("coordination options are nil")
	}
	n := cloneCoordinationOptions(o)
	if n.NodeID == 0 || n.Path == "" {
		return ErrorIllegalArgument.WithMessage("coordination requires a nonzero node ID and WAL path")
	}
	if n.HeartbeatInterval <= 0 || n.ElectionMin <= 0 || n.HeartbeatInterval > n.ElectionMin/3 || n.ElectionMax <= n.ElectionMin {
		return ErrorIllegalArgument.WithMessage("coordination requires positive intervals, election min at least three heartbeats, and election max greater than min")
	}
	return nil
}

func validateCoordinationMembers(members map[uint64]string) error {
	if len(members) == 0 || len(members) > 256 {
		return ErrorIllegalArgument.WithMessage("cluster coordination requires 1 to 256 fixed members")
	}
	addresses := make(map[string]bool, len(members))
	for id, address := range members {
		normalized, ok := utils.NormalizeRemoteAddress(address)
		if id == 0 || !ok || addresses[normalized] {
			return ErrorIllegalArgument.WithMessage("coordination members require nonzero IDs and unique remote addresses")
		}
		addresses[normalized] = true
	}
	return nil
}

// WithActorSystemClusterCoordination 托管本地协调节点，复制配置；需同时启用 Remoting。
// Start 确认本地 WAL 初始化成功，选主异步进行，不表示已经取得多数派。
func WithActorSystemClusterCoordination(options ClusterCoordinationOptions) ActorSystemClusterOption {
	snapshot := cloneCoordinationOptions(&options)
	return func(o *ActorSystemClusterOptions) { o.Coordination = cloneCoordinationOptions(snapshot) }
}

type CoordinationRole uint8

const (
	CoordinationFollower CoordinationRole = iota
	CoordinationCandidate
	CoordinationLeader
)

// CoordinationStatus 是本地协调节点的观察，不是实时健康、多数派授权或写入租约。
type CoordinationStatus struct {
	ClusterName          string
	NodeID               uint64
	Role                 CoordinationRole
	Term                 uint64
	Leader               uint64 // 本地所知 Leader，0 表示未知
	Commit               uint64 // 本地提交位置
	Applied              uint64 // 本地状态机应用位置
	ConfigurationVersion uint64 // 本地持久化的投票配置版本，不表示当前具有多数派
}
