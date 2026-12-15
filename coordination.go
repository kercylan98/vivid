package vivid

import (
	"fmt"
	"slices"
	"time"

	"github.com/kercylan98/vivid/internal/utils"
)

// ClusterCoordinationOptions 配置本集群在当前系统托管的协调节点。
// NodeID 必须存在于集群 CoordinationMembers，或由 Bootstrap 绑定为新 Learner；各节点使用独立 WAL。
type ClusterCoordinationOptions struct {
	NodeID            uint64                 // 本节点稳定编号，非零，由初始成员或 Bootstrap 绑定
	Path              string                 // 本节点 WAL 路径，父目录须已存在
	Create            bool                   // true 仅用于首次创建；false 恢复已有数据，缺失时报错
	Bootstrap         *CoordinationBootstrap // 新 Learner 首次引导凭据；仅用于接收已登记副本
	HeartbeatInterval time.Duration          // 心跳与驱动周期，0 使用 100ms
	ElectionMin       time.Duration          // 最短竞选等待，0 使用 1s，至少为心跳周期的三倍
	ElectionMax       time.Duration          // 最长竞选等待，0 使用 2s，须大于 ElectionMin
}

// CoordinationBootstrap 绑定一个已登记的 Learner 身份，不授予投票或接纳资格。
// 应通过可信管理通道传递；摘要用于核对存储依据，不提供认证或多数派证明。
type CoordinationBootstrap struct {
	ClusterName string
	NodeID      uint64
	Address     string
	Revision    uint64
	Digest      [32]byte
}

func (b *CoordinationBootstrap) validate(clusterName string, nodeID uint64) error {
	if b == nil {
		return nil
	}
	address, ok := utils.NormalizeRemoteAddress(b.Address)
	if !utils.IsValidClusterLabel(b.ClusterName) || b.ClusterName != clusterName || b.NodeID != nodeID || !ok || address != b.Address || b.Revision == 0 || b.Digest == [32]byte{} {
		return ErrorIllegalArgument.WithMessage("invalid coordination bootstrap identity")
	}
	return nil
}

func cloneCoordinationOptions(options *ClusterCoordinationOptions) *ClusterCoordinationOptions {
	if options == nil {
		return nil
	}
	copy := *options
	if copy.Bootstrap != nil {
		bootstrap := *copy.Bootstrap
		copy.Bootstrap = &bootstrap
	}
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
	if n.Bootstrap != nil {
		return n.Bootstrap.validate(n.Bootstrap.ClusterName, n.NodeID)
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
	RegistrationRevision uint64 // 本地已提交、应用并构造联络引用的登记版本，0 表示尚未完成
	Learner              bool   // 当前配置中的非投票成员，不包含尚未接纳的引导副本
	Joint                bool   // 配置尚未稳定完成，最终记录持久化前需要新旧两组多数派
	Removed              bool   // 已从当前配置移除
	Bootstrapping        bool   // 已预留的接收副本，尚未正式接纳为 Learner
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
	Replacement *CoordinationMemberReplacementStatus // 本地已应用的替换意图，成功声明不表示替换完成
}

// ReplaceMember 用已接纳的 Learner 替换一个现有成员，保留其他成员及其角色。
// 返回独立的变更请求；由 ChangeCoordinationConfiguration 复核版本及晋升所需的复制进度。
func (c CoordinationConfiguration) ReplaceMember(oldID, learnerID uint64) (CoordinationConfigurationChange, error) {
	if c.Pending != nil {
		return CoordinationConfigurationChange{}, ErrorCoordinationChangeInProgress
	}
	if oldID == 0 || learnerID == 0 || oldID == learnerID {
		return CoordinationConfigurationChange{}, ErrorIllegalArgument.WithMessage("replacement requires distinct nonzero member IDs")
	}
	change := CoordinationConfigurationChange{ExpectedVersion: c.Stable.Version, Voters: slices.Clone(c.Stable.Voters), Learners: slices.Clone(c.Stable.Learners)}
	if err := change.Validate(); err != nil {
		return CoordinationConfigurationChange{}, err
	}
	target := slices.Index(change.Learners, learnerID)
	if target < 0 {
		return CoordinationConfigurationChange{}, ErrorCoordinationConflict
	}
	if i := slices.Index(change.Voters, oldID); i >= 0 {
		change.Voters[i] = learnerID
		slices.Sort(change.Voters)
		change.Learners = slices.Delete(change.Learners, target, target+1)
	} else if i := slices.Index(change.Learners, oldID); i >= 0 {
		change.Learners = slices.Delete(change.Learners, i, i+1)
	} else {
		return CoordinationConfigurationChange{}, ErrorCoordinationConflict
	}
	return change, nil
}

// CoordinationMemberReplacement 声明或修正一次持久化替换意图；目标须先完成 Learner 预留。
// ExpectedRevision 首次为0，后续使用查询版本；Cancel 取消未进入联合阶段的意图。
// Timeout 默认5秒，仅等待意图提交，不等待接纳、追平或最终替换。
type CoordinationMemberReplacement struct {
	OldID, LearnerID, ExpectedRevision uint64
	Cancel                             bool
	Timeout                            time.Duration
}

func (r CoordinationMemberReplacement) Validate() error {
	if r.Timeout < 0 || r.Cancel && (r.ExpectedRevision == 0 || r.OldID != 0 || r.LearnerID != 0) || !r.Cancel && (r.OldID == 0 || r.LearnerID == 0 || r.OldID == r.LearnerID) {
		return ErrorIllegalArgument.WithMessage("replacement requires distinct member IDs or a cancellation revision, and nonnegative timeout")
	}
	return nil
}

type CoordinationReplacementPhase uint8

const (
	CoordinationReplacementWaitingAdmission CoordinationReplacementPhase = iota
	CoordinationReplacementWaitingCatchup
	CoordinationReplacementChanging
	CoordinationReplacementCompleted
	CoordinationReplacementStale
	CoordinationReplacementCancelled
)

// CoordinationMemberReplacementStatus 是本地观察；Revision 标识意图，不是配置版本或多数派授权。
type CoordinationMemberReplacementStatus struct {
	OldID, LearnerID, Revision uint64
	Phase                      CoordinationReplacementPhase
}

// CoordinationConfigurationChange 提交完整目标，移除的成员编号不得重新加入。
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

// CoordinationLearnerRequest 请求 Leader 登记目标地址并预留不可替换的 Learner 身份。
// Timeout 默认 5 秒且包含排队时间；超时后先查询，再用相同编号和地址继续。
type CoordinationLearnerRequest struct {
	ID      uint64
	Address string
	Timeout time.Duration
}

// CoordinationLearnerAdmission 等待目标在本任确认指定预留，再提交正式Learner接纳。
// Timeout 默认5秒，包含排队、确认和提交；不授予投票权，不自动转发或重试。
type CoordinationLearnerAdmission struct {
	ID, ReservationRevision, ExpectedVersion uint64
	Timeout                                  time.Duration
}

func (r CoordinationLearnerAdmission) Validate() error {
	if r.ID == 0 || r.ReservationRevision == 0 || r.ExpectedVersion == 0 || r.Timeout < 0 {
		return ErrorIllegalArgument.WithMessage("learner admission requires an ID, reservation revision, configuration version and nonnegative timeout")
	}
	return nil
}

func (r CoordinationLearnerRequest) Validate() error {
	if r.ID == 0 || r.Timeout < 0 {
		return ErrorIllegalArgument.WithMessage("learner preparation requires a nonzero ID and nonnegative timeout")
	}
	if _, ok := utils.NormalizeRemoteAddress(r.Address); !ok {
		return ErrorIllegalArgument.WithMessage("learner preparation requires a remote address")
	}
	return nil
}

// CoordinationLearnerPhase 表示本地已应用的成员准备阶段。
type CoordinationLearnerPhase uint8

const (
	CoordinationLearnerUnregistered CoordinationLearnerPhase = iota
	CoordinationLearnerRegistered
	CoordinationLearnerReserved
	CoordinationLearnerAdmitted
	CoordinationLearnerRemoved
)

// CoordinationLearnerPreparation 是准备请求的本地结果；仅 Reserved 提供首次启动凭据。
// 它不表示目标已在线、追平或取得投票权。
type CoordinationLearnerPreparation struct {
	ID, Applied, RegistrationRevision, ReservationRevision uint64
	Address                                                string
	Phase                                                  CoordinationLearnerPhase
	Bootstrap                                              *CoordinationBootstrap
}

// CoordinationLearnerError 保留结果未知时最后尝试的日志位置；不表示该阶段已经提交。
type CoordinationLearnerError struct {
	ID, Index, Term uint64
	Err             error
}

func (e *CoordinationLearnerError) Error() string {
	return fmt.Sprintf("coordination learner %d at %d/%d: %v", e.ID, e.Index, e.Term, e.Err)
}

func (e *CoordinationLearnerError) Unwrap() error { return e.Err }

// CoordinationConfigurationResult 成功时表示目标版本已经稳定并应用。
// Index/Term 标识本次配置或Learner接纳提案，不提供后续业务操作的多数派授权。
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
