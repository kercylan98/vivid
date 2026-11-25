package vivid

import (
	"fmt"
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
		return ErrorIllegalArgument.WithMessage("cluster coordination requires 1 to 256 registered members")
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
	RegistrationRevision uint64 // 本地已提交并应用的地址登记版本，0 表示尚未完成初始化登记
	Learner              bool   // 当前成员不参与本地竞选或计票
	Joint                bool   // 正在联合阶段，提交仍需新旧两组多数派
	Removed              bool   // 已从当前配置移除
}

// CoordinationMembers 是一个配置版本的成员角色副本，编号仍使用集群登记的地址表。
type CoordinationMembers struct {
	Version          uint64
	Voters, Learners []uint64
}

// CoordinationConfiguration 是托管节点的本地观察；Pending 为尚未稳定完成的目标。
// 返回切片互不别名，不提供线性一致读、多数派授权或持续健康保证。
type CoordinationConfiguration struct {
	ClusterName string
	NodeID      uint64
	Stable      CoordinationMembers
	Pending     *CoordinationMembers
	Applied     uint64
}

// CoordinationConfigurationChange 提交完整目标，成员编号必须已经登记。
// ExpectedVersion 比较当前稳定版本；Timeout 默认 5 秒，负值无效，预算包含内部排队。
type CoordinationConfigurationChange struct {
	ExpectedVersion  uint64
	Voters, Learners []uint64
	Timeout          time.Duration
}

func (c CoordinationConfigurationChange) Validate() error {
	if c.ExpectedVersion == 0 || c.Timeout < 0 || len(c.Voters) == 0 || len(c.Voters) > 256 || len(c.Learners) > 256-len(c.Voters) {
		return ErrorIllegalArgument.WithMessage("coordination change requires a version, 1 to 256 total members and nonnegative timeout")
	}
	seen := make(map[uint64]bool, len(c.Voters)+len(c.Learners))
	for _, members := range [][]uint64{c.Voters, c.Learners} {
		for _, id := range members {
			if id == 0 || seen[id] {
				return ErrorIllegalArgument.WithMessage("coordination change requires distinct nonzero member IDs")
			}
			seen[id] = true
		}
	}
	return nil
}

// CoordinationConfigurationResult 成功时表示目标版本已经稳定并应用。
// Index/Term 标识本次联合提案，不提供后续业务操作的多数派授权。
type CoordinationConfigurationResult struct {
	Version, Index, Term uint64
}

// CoordinationChangeError 保留已经开始的提案位置，供结果未知后的诊断使用。
// 没有收到该错误不代表请求未开始；Future.Close 和系统停止也不能撤销已投递请求。
type CoordinationChangeError struct {
	Version, Index, Term uint64
	Err                  error
}

func (e *CoordinationChangeError) Error() string {
	return fmt.Sprintf("coordination configuration %d at %d/%d: %v", e.Version, e.Index, e.Term, e.Err)
}

func (e *CoordinationChangeError) Unwrap() error { return e.Err }
