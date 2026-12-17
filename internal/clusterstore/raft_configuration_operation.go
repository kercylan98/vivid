package clusterstore

import (
	"crypto/sha256"
	"errors"
	"slices"
	"time"

	"github.com/kercylan98/vivid"
)

var (
	ErrInvalidRaftConfigurationRequest = errors.New("invalid raft configuration request")
	ErrRaftConfigurationTimeout        = errors.New("raft configuration wait timed out")
)

// RaftRuntimeChangeConfiguration 调整初始或已提交接纳的成员，ExpectedVersion须匹配稳定版本。
// 驱动自动推进两阶段；Timeout 为 0 时等待 5 秒，超时不撤销已开始的变更，也不自动重发请求。
type RaftRuntimeChangeConfiguration struct {
	ExpectedVersion  uint64
	Voters, Learners []uint64
	Timeout          time.Duration
	public           bool
}

// NewCoordinationChangeRequest 冻结公共调用参数，沿用同一串行管理流程。
func NewCoordinationChangeRequest(change vivid.CoordinationConfigurationChange) RaftRuntimeChangeConfiguration {
	return RaftRuntimeChangeConfiguration{ExpectedVersion: change.ExpectedVersion, Voters: slices.Clone(change.Voters), Learners: slices.Clone(change.Learners), Timeout: change.Timeout, public: true}
}

type CoordinationConfigurationRequest struct{}

// RaftRuntimeConfigurationResult 成功表示目标版本已经稳定并应用，不表示持续多数派可用。
// Index/Term 标识本次配置或接纳提案；ErrRaftOutcomeUnknown 要求查询实际配置，不能盲目重试。
type RaftRuntimeConfigurationResult struct {
	Version, Index, Term uint64
	Err                  error
}

type RaftRuntimeConfigurationRequest struct{}

// RaftRuntimeConfiguration 是本地已发布配置的副本，Pending 为尚未稳定完成的联合目标。
// 它不是线性一致查询或多数派授权；Applied 用于区分配置发布与业务应用位置。
type RaftRuntimeConfiguration struct {
	Stable  RaftConfig
	Pending *RaftConfig
	Applied uint64
	Err     error
}

func (a *RaftActor) configuration(ctx raftRuntimeContext, public bool) {
	result := RaftRuntimeConfiguration{Applied: a.applied, Err: a.available()}
	if result.Err == nil {
		result.Stable = a.node.config
		if progress := a.node.configuration; progress != nil {
			result.Stable = progress.stable
			if progress.jointIndex != 0 {
				pending := progress.stable
				pending.Version = progress.pending.Version
				pending.Voters, pending.Learners = slices.Clone(progress.pending.Voters), slices.Clone(progress.pending.Learners)
				pending.Registration = slices.Clone(pending.Registration)
				if pending.Bootstrap != nil {
					copy := *pending.Bootstrap
					pending.Bootstrap = &copy
				}
				result.Pending = &pending
			}
		}
		result.Stable.Voters, result.Stable.Learners = slices.Clone(result.Stable.Voters), slices.Clone(result.Stable.Learners)
		result.Stable.Registration = slices.Clone(result.Stable.Registration)
		if result.Stable.Bootstrap != nil {
			copy := *result.Stable.Bootstrap
			result.Stable.Bootstrap = &copy
		}
	}
	if !public {
		ctx.Reply(result)
		return
	}
	if result.Err != nil {
		ctx.Reply(vivid.ErrorCoordinationUnavailable.With(result.Err))
		return
	}
	response := vivid.CoordinationConfiguration{Replacement: a.replacementStatus(), ClusterName: result.Stable.GroupID, NodeID: result.Stable.NodeID, Applied: result.Applied,
		Stable: vivid.CoordinationMembers{Version: result.Stable.Version, Voters: result.Stable.Voters, Learners: result.Stable.Learners}}
	if result.Pending != nil {
		response.Pending = &vivid.CoordinationMembers{Version: result.Pending.Version, Voters: result.Pending.Voters, Learners: result.Pending.Learners}
	}
	ctx.Reply(response)
}

type raftConfigurationWait struct {
	sender    vivid.ActorRef
	target    [sha256.Size]byte
	result    RaftRuntimeConfigurationResult
	deadline  time.Time
	public    bool
	admission *RaftRuntimeAdmitLearner // 未提出时保留确认等待；仍共用唯一配置管理名额
}

// raftConfigurationAdvance 只在串行队列内部生成，完成推进不依赖原请求的等待者。
type raftConfigurationAdvance struct{}

func configurationWaitTimeout(timeout time.Duration) time.Duration {
	if timeout == 0 {
		return 5 * time.Second
	}
	return timeout
}

func (n *RaftNode) prepareConfigurationEntry(kind RaftEntryType, data []byte) (*raftProposal, error) {
	var record raftConfigurationChange
	var err error
	if kind == RaftEntryLearnerAdmission {
		var admission raftLearnerAdmission
		admission, err = decodeLearnerAdmission(data)
		record = admission.change
	} else {
		record, err = decodeRaftConfigurationChange(data)
	}
	if err != nil {
		return nil, err
	}
	last, err := n.storage.LastIndex()
	if err != nil {
		return nil, n.fail(err)
	}
	if last == ^uint64(0) {
		return nil, ErrRaftExhausted
	}
	hard := n.hard
	// 只有新旧两组均由本地一票满足时才原子提交，不能套用旧单投票组的快捷路径。
	if n.quorum().single(n.config.NodeID) && (kind == RaftEntryConfigurationFinal || len(record.Voters) == 1 && record.Voters[0] == n.config.NodeID) {
		hard.Commit = last + 1
	}
	proposal := &raftProposal{index: last + 1}
	if err := n.preparePersistence(&proposal.raftPersistence, hard, []RaftEntry{{Index: last + 1, Term: hard.Term, Type: kind, Data: data}}); err != nil {
		return nil, err
	}
	return proposal, nil
}

func (a *RaftActor) configurationAdvanceReady() bool {
	if a.available() != nil || a.node.role != RaftLeader {
		return false
	}
	progress := a.node.configuration
	return progress != nil && progress.jointIndex != 0 && progress.jointIndex <= a.node.hard.Commit && progress.finalIndex == 0
}

func (a *RaftActor) prepareConfigurationOperation(operation *raftOperation) bool {
	if _, ok := operation.request.message.(raftLearnerAdmissionAdvance); ok {
		return a.prepareLearnerAdmissionAdvance(operation)
	}
	message, requested := operation.request.message.(RaftRuntimeChangeConfiguration)
	admission, admitting := operation.request.message.(RaftRuntimeAdmitLearner)
	if admitting && admission.current && a.available() == nil {
		prepared := a.learnerPreparationStatus(admission.ID)
		if prepared.Err != nil {
			replyConfiguration(&operation.context, operation.request.sender, RaftRuntimeConfigurationResult{Err: prepared.Err}, true)
			return true
		}
		admission.ExpectedVersion = a.node.configurationVersion()
		admission.reservationRevision = prepared.ReservationRevision
	}
	if admitting {
		message = RaftRuntimeChangeConfiguration{ExpectedVersion: admission.ExpectedVersion, Timeout: admission.Timeout, public: admission.public}
		requested = true
	}
	if !requested {
		if _, ok := operation.request.message.(raftConfigurationAdvance); !ok {
			return false
		}
	}
	var data []byte
	var err error
	kind := RaftEntryConfigurationFinal
	if requested {
		kind = RaftEntryConfiguration
		if admitting {
			kind = RaftEntryLearnerAdmission
		}
		err = a.available()
		if err == nil && (message.Timeout < 0 || message.ExpectedVersion == 0 || operation.request.sender == nil || !admitting && !validRaftMemberCount(len(message.Voters), len(message.Learners))) {
			err = ErrInvalidRaftConfigurationRequest
		}
		if err == nil && a.node.role != RaftLeader {
			err = ErrRaftNotLeader
		}
		if err == nil && !admitting && !a.validPlacement(message.Voters) {
			err = ErrInvalidRaftConfigurationRequest
		}
		if err == nil && a.configurationWait != nil {
			err = ErrRaftConfigurationInProgress
		}
		if err == nil && message.ExpectedVersion != a.node.configurationVersion() {
			err = ErrRaftConfigurationConflict
		}
		if err == nil {
			if admitting {
				if admission.public {
					err = a.checkAdmissionRequest(admission)
				}
				if err == nil {
					data, err = a.learnerAdmissionData(admission.ID)
				}
			} else {
				data, err = a.node.configurationData(message.Voters, message.Learners)
			}
		}
		if admitting && admission.public && errors.Is(err, ErrRaftLearnerUnconfirmed) {
			a.configurationWait = &raftConfigurationWait{sender: operation.request.sender, public: true, admission: &admission,
				result: RaftRuntimeConfigurationResult{Term: a.node.hard.Term}, deadline: operation.request.admitted.Add(configurationWaitTimeout(admission.Timeout))}
			return true
		}
	} else if a.configurationAdvanceReady() {
		data, err = a.node.configurationCompletionData()
	} else {
		return true
	}
	if err == nil {
		operation.proposal, err = a.node.prepareConfigurationEntry(kind, data)
	}
	if err != nil {
		if requested {
			replyConfiguration(&operation.context, operation.request.sender, RaftRuntimeConfigurationResult{Err: err}, message.public)
		}
		a.checkFailure()
		return true
	}
	if requested {
		record, _ := decodeRaftConfigurationChange(data) // 已由配置准备校验，等待记录只保存规范目标的指纹。
		if admitting {
			decoded, _ := decodeLearnerAdmission(data)
			record = decoded.change
		}
		target := a.node.config
		target.Version, target.Voters, target.Learners = record.Version, record.Voters, record.Learners
		a.configurationWait = &raftConfigurationWait{sender: operation.request.sender, target: raftConfigurationIdentity(target), public: message.public,
			result: RaftRuntimeConfigurationResult{Version: record.Version, Index: operation.proposal.index, Term: operation.proposal.hard.Term}, deadline: operation.request.admitted.Add(configurationWaitTimeout(message.Timeout))}
	}
	return true
}

func (a *RaftActor) finishConfigurationOperation(operation *raftOperation) {
	_, out, err := a.node.advanceProposal(operation.proposal)
	if err == nil {
		a.messages(&operation.context, out)
	} else if a.configurationWait != nil {
		a.endConfigurationWait(&operation.context, err)
	}
	a.checkFailure()
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}

func (a *RaftActor) checkConfigurationWait(ctx raftRuntimeContext) {
	a.checkLearnerPreparation(ctx)
	wait := a.configurationWait
	if wait == nil {
		return
	}
	if !time.Now().Before(wait.deadline) {
		a.endConfigurationWait(ctx, ErrRaftConfigurationTimeout)
		return
	}
	err := a.available()
	if err == nil {
		progress := a.node.configuration
		// 完成记录可能同时移除本地 Leader，先确认已稳定的目标，再判断失权。
		if wait.result.Index != 0 && progress != nil && progress.jointIndex == 0 && progress.pendingAdmission == nil && progress.stable.Version == wait.result.Version && raftConfigurationIdentity(progress.stable) == wait.target && a.applied == a.node.hard.Commit {
			a.configurationWait = nil
			replyConfiguration(ctx, wait.sender, wait.result, wait.public)
			return
		}
		if a.node.role != RaftLeader || a.node.hard.Term != wait.result.Term {
			err = ErrRaftNotLeader
		}
		if err == nil && wait.admission != nil && wait.result.Index == 0 && wait.admission.ExpectedVersion != a.node.configurationVersion() {
			err = ErrRaftConfigurationConflict
		}
	}
	if err != nil {
		a.endConfigurationWait(ctx, err)
	}
}

func (a *RaftActor) endConfigurationWait(ctx raftRuntimeContext, err error) {
	wait := a.configurationWait
	if wait == nil {
		return
	}
	a.configurationWait = nil
	result := wait.result
	result.Err = err
	if result.Index != 0 {
		result.Err = errors.Join(ErrRaftOutcomeUnknown, err)
	}
	replyConfiguration(ctx, wait.sender, result, wait.public)
}

func replyConfiguration(ctx raftRuntimeContext, sender vivid.ActorRef, result RaftRuntimeConfigurationResult, public bool) {
	if !public {
		ctx.Tell(sender, result)
		return
	}
	if result.Err == nil {
		ctx.Tell(sender, vivid.CoordinationConfigurationResult{Version: result.Version, Index: result.Index, Term: result.Term})
		return
	}
	err := coordinationConfigurationError(result.Err)
	if errors.Is(result.Err, ErrRaftOutcomeUnknown) {
		err = &vivid.CoordinationChangeError{Version: result.Version, Index: result.Index, Term: result.Term, Err: err}
	}
	ctx.Tell(sender, err)
}

func coordinationConfigurationError(err error) error {
	var mapped error
	switch {
	case errors.Is(err, ErrRaftNotLeader):
		mapped = vivid.ErrorCoordinationNotLeader.With(err)
	case errors.Is(err, ErrRaftConfigurationConflict), errors.Is(err, ErrMemberRegistrationConflict):
		mapped = vivid.ErrorCoordinationConflict.With(err)
	case errors.Is(err, ErrRaftConfigurationInProgress), errors.Is(err, ErrLearnerPreparationInProgress):
		mapped = vivid.ErrorCoordinationChangeInProgress.With(err)
	case errors.Is(err, ErrRaftLearnerNotReady):
		mapped = vivid.ErrorCoordinationLearnerNotReady.With(err)
	case errors.Is(err, ErrRaftConfigurationUnsupported):
		mapped = vivid.ErrorCoordinationMemberNotRegistered.With(err)
	case errors.Is(err, ErrRaftConfigurationTimeout), errors.Is(err, ErrRaftExecutionTimeout):
		mapped = vivid.ErrorCoordinationTimeout.With(err)
	case errors.Is(err, ErrInvalidRaftConfigurationRequest), errors.Is(err, ErrInvalidRaftConfigurationChange), errors.Is(err, ErrInvalidRaftConfig), errors.Is(err, ErrInvalidRaftBootstrap), errors.Is(err, ErrInvalidCommand):
		mapped = vivid.ErrorIllegalArgument.With(err)
	case errors.Is(err, ErrRaftOperationCapacity), errors.Is(err, ErrRaftCapacity), errors.Is(err, ErrJournalCapacity):
		mapped = vivid.ErrorCoordinationOverloaded.With(err)
	default:
		mapped = vivid.ErrorCoordinationUnavailable.With(err)
	}
	if errors.Is(err, ErrRaftOutcomeUnknown) {
		return vivid.ErrorCoordinationOutcomeUnknown.With(mapped)
	}
	return mapped
}
