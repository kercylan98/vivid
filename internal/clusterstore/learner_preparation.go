package clusterstore

import (
	"bytes"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/utils"
)

var ErrLearnerPreparationInProgress = errors.New("learner preparation is already in progress")

// RaftRuntimePrepareLearner 在本地Leader依次提交登记与不可替换预留，不创建目标或授予角色。
// Timeout默认5秒，包含排队；结果未知后可查询，再以相同编号、地址和地域继续，不替换已有身份。
type RaftRuntimePrepareLearner struct {
	ID         uint64
	Address    string
	DataCenter string
	Timeout    time.Duration
	public     bool
}

// NewCoordinationLearnerRequest 规范化公共地址，沿用内部有界准备流程。
func NewCoordinationLearnerRequest(request CoordinationLearnerRequest) RaftRuntimePrepareLearner {
	address, _ := utils.NormalizeRemoteAddress(request.Address)
	return RaftRuntimePrepareLearner{ID: request.ID, Address: address, DataCenter: request.DataCenter, Timeout: request.Timeout, public: true}
}

type RaftLearnerPreparationPhase uint8

const (
	RaftLearnerUnregistered RaftLearnerPreparationPhase = iota
	RaftLearnerRegistered
	RaftLearnerReserved
	RaftLearnerAdmitted
	RaftLearnerRemoved
)

type RaftRuntimeLearnerPreparationRequest struct {
	ID     uint64
	public bool
}

func NewCoordinationLearnerQuery(id uint64) RaftRuntimeLearnerPreparationRequest {
	return RaftRuntimeLearnerPreparationRequest{ID: id, public: true}
}

// RaftRuntimeLearnerPreparation 是本地已应用状态，不证明历史请求结果或持续健康。
// Reserved起Config可用于可信引导交接；Index/Term仅在管理回执中标识最后尝试的日志。
type RaftRuntimeLearnerPreparation struct {
	ID, Applied, RegistrationRevision, ReservationRevision uint64
	Address                                                string
	DataCenter                                             string
	Phase                                                  RaftLearnerPreparationPhase
	Config                                                 RaftConfig
	Index, Term                                            uint64
	Err                                                    error
}

type raftLearnerPreparation struct {
	request     RaftRuntimePrepareLearner
	sender      vivid.ActorRef
	started     time.Time
	leaderTerm  uint64
	index, term uint64
	pending     bool
	err         error
	observed    RaftRuntimeLearnerPreparation
}

type raftLearnerPreparationAdvance struct{}

func (a *RaftActor) learnerPreparationStatus(id uint64) RaftRuntimeLearnerPreparation {
	r := RaftRuntimeLearnerPreparation{ID: id, Applied: a.applied, Err: a.available()}
	if r.Err != nil {
		return r
	}
	if id == 0 || a.opts.Config.member(id) || len(a.opts.Config.Registration) == 0 {
		r.Err = ErrInvalidRaftBootstrap
		return r
	}
	members, revision, err := a.store.RegisteredMembers()
	if err != nil {
		r.Err = err
		return r
	}
	r.RegistrationRevision = revision
	for _, member := range members {
		if member.ID == id {
			r.Address, r.DataCenter, r.Phase = member.Address, member.DataCenter, RaftLearnerRegistered
			break
		}
	}
	if _, exists := a.store.records[learnerReservationKey(id)]; !exists {
		return r
	}
	r.Config, r.ReservationRevision, r.Err = a.store.reservedRaftBootstrap(a.opts.Config, id)
	if r.Err == nil {
		r.Address, r.Phase = r.Config.Bootstrap.Address, RaftLearnerReserved
		if admission := a.node.configuration.admission(id); admission != nil && admission.index <= a.applied {
			r.Phase = RaftLearnerAdmitted
			if !a.node.member(id) {
				r.Phase = RaftLearnerRemoved
			}
		}
	}
	return r
}

func (a *RaftActor) replyLearnerPreparation(ctx raftRuntimeContext, sender vivid.ActorRef, result RaftRuntimeLearnerPreparation, public bool) {
	if !public {
		ctx.Tell(sender, result)
		return
	}
	if result.Err != nil {
		err := coordinationConfigurationError(result.Err)
		if errors.Is(result.Err, ErrRaftOutcomeUnknown) {
			err = &CoordinationLearnerError{ID: result.ID, Index: result.Index, Term: result.Term, Err: err}
		}
		ctx.Tell(sender, err)
		return
	}
	ctx.Tell(sender, *publicLearnerPreparation(result))
}

func publicLearnerPreparation(result RaftRuntimeLearnerPreparation) *CoordinationLearnerPreparation {
	preparation := &CoordinationLearnerPreparation{
		ID: result.ID, Applied: result.Applied, Address: result.Address, DataCenter: result.DataCenter, Phase: CoordinationLearnerPhase(result.Phase),
		RegistrationRevision: result.RegistrationRevision, ReservationRevision: result.ReservationRevision,
	}
	if result.Phase == RaftLearnerReserved && result.Config.Bootstrap != nil {
		preparation.Bootstrap = &vivid.CoordinationBootstrap{
			ClusterName: result.Config.GroupID, NodeID: result.Config.NodeID,
			Address: result.Config.Bootstrap.Address, DataCenter: result.Config.Bootstrap.DataCenter, Revision: result.Config.Bootstrap.Revision,
			Digest: result.Config.Bootstrap.Digest,
		}
	}
	return preparation
}

// learnerPreparationCommand 每个阶段只读取已应用依据；后接纳Leader仍沿用原组锚点。
func (a *RaftActor) learnerPreparationCommand(m RaftRuntimePrepareLearner) (Command, RaftRuntimeLearnerPreparation) {
	r := a.learnerPreparationStatus(m.ID)
	if r.Err != nil {
		return Command{}, r
	}
	if r.Address != "" && (r.Address != m.Address || r.DataCenter != m.DataCenter) {
		r.Err = ErrMemberRegistrationConflict
		return Command{}, r
	}
	if r.Phase >= RaftLearnerReserved {
		return Command{}, r
	}
	var command Command
	if r.Phase == RaftLearnerRegistered {
		initial := a.opts.Config
		// 去掉来源自己的引导身份，仅在准备边界选择一个原组编号以校验初始声明。
		initial.NodeID, initial.Bootstrap = initial.Voters[0], nil
		command, r.Err = a.store.PrepareLearnerReservation(initial, m.ID)
	} else {
		members, revision, err := a.store.RegisteredMembers()
		if err != nil || revision == 0 || len(members) >= maxRaftMembers {
			r.Err = ErrInvalidRaftBootstrap
			if len(members) >= maxRaftMembers {
				r.Err = ErrRaftCapacity
			}
			return Command{}, r
		}
		members = append(members, RegisteredMember{ID: m.ID, Address: m.Address, DataCenter: m.DataCenter})
		command, r.Err = RegisterMembersCommand(revision, members)
	}
	return command, r
}

func (a *RaftActor) learnerPreparationAdvanceReady() bool {
	p := a.learnerPreparation
	return p != nil && !p.pending
}

func (a *RaftActor) prepareLearnerOperation(operation *raftOperation) bool {
	m, requested := operation.request.message.(RaftRuntimePrepareLearner)
	if !requested {
		if _, ok := operation.request.message.(raftLearnerPreparationAdvance); !ok {
			return false
		}
		if a.learnerPreparation == nil {
			return true
		}
		m = a.learnerPreparation.request
	}
	if m.DataCenter == "" && a.opts.Placement != nil {
		m.DataCenter = a.opts.Placement.DataCenters[m.ID]
	}
	if requested {
		err := a.available()
		if err == nil && (operation.request.sender == nil || m.ID == 0 || m.Timeout < 0 || !validMemberAddress(m.Address) || !validMemberDataCenter(m.DataCenter)) {
			err = ErrInvalidRaftBootstrap
		}
		if err == nil && a.node.role != RaftLeader {
			err = ErrRaftNotLeader
		}
		if err == nil && a.learnerPreparation != nil {
			err = ErrLearnerPreparationInProgress
		}
		if err != nil {
			a.replyLearnerPreparation(&operation.context, operation.request.sender, RaftRuntimeLearnerPreparation{ID: m.ID, Err: err}, m.public)
			return true
		}
		a.learnerPreparation = &raftLearnerPreparation{request: m, sender: operation.request.sender, started: operation.request.admitted, leaderTerm: a.node.hard.Term}
	}
	p := a.learnerPreparation
	command, observed := a.learnerPreparationCommand(m)
	p.observed = observed
	if observed.Err != nil || command.Operation == 0 {
		a.endLearnerPreparation(&operation.context, observed.Err)
		return true
	}
	data, err := EncodeCommand(command)
	// 已提出但未提交的同一阶段沿用原日志，超时或换Leader后不能重复追加。
	if err == nil && a.storage != nil {
		for _, entry := range a.storage.state.entries {
			if entry.Index > a.node.hard.Commit && entry.Type == RaftEntryNormal && (bytes.Equal(entry.Data, data) || learnerPreparationMatches(entry.Data, m)) {
				p.index, p.term, p.pending = entry.Index, entry.Term, true
				return true
			}
		}
	}
	if err == nil {
		operation.proposal, err = a.node.prepareProposal(data)
	}
	if err != nil {
		a.endLearnerPreparation(&operation.context, err)
		a.checkFailure()
		return true
	}
	p.index, p.term, p.pending = operation.proposal.index, operation.proposal.hard.Term, true
	return true
}

func learnerPreparationMatches(data []byte, m RaftRuntimePrepareLearner) bool {
	command, err := DecodeCommand(data)
	if err != nil {
		return false
	}
	switch command.Operation {
	case RegisterMembers:
		members, err := decodeRegisteredMembers(command.Value)
		if err == nil {
			for _, member := range members {
				if member.ID == m.ID {
					return member.Address == m.Address && member.DataCenter == m.DataCenter
				}
			}
		}
	case ReserveLearner:
		r, err := decodeLearnerReservation(command.Value)
		return err == nil && r.ID == m.ID && r.Address == m.Address && r.DataCenter == m.DataCenter
	}
	return false
}

func (a *RaftActor) finishLearnerOperation(operation *raftOperation) {
	_, out, err := a.node.advanceProposal(operation.proposal)
	if err != nil {
		a.endLearnerPreparation(&operation.context, err)
	} else {
		a.messages(&operation.context, out)
	}
	a.checkFailure()
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}

func (a *RaftActor) appliedLearnerPreparation(entry RaftEntry, result Result) {
	p := a.learnerPreparation
	if p == nil || !p.pending || entry.Index != p.index {
		return
	}
	p.pending = false
	p.err = result.Err
	if entry.Term != p.term || entry.Type != RaftEntryNormal || len(entry.Data) == 0 {
		p.err = ErrRaftOutcomeUnknown
	} else if p.err == nil && !result.Applied {
		p.err = ErrMemberRegistrationConflict
	}
}

func (a *RaftActor) checkLearnerPreparation(ctx raftRuntimeContext) {
	p := a.learnerPreparation
	if p == nil {
		return
	}
	err := a.available()
	if err == nil && (a.node.role != RaftLeader || a.node.hard.Term != p.leaderTerm) {
		err = ErrRaftNotLeader
	}
	if err == nil && !time.Now().Before(p.started.Add(configurationWaitTimeout(p.request.Timeout))) {
		err = ErrRaftExecutionTimeout
	}
	if err == nil {
		err = p.err
	}
	if err != nil {
		a.endLearnerPreparation(ctx, err)
	} else if !p.pending {
		p.observed = a.learnerPreparationStatus(p.request.ID)
		if p.observed.Err != nil || p.observed.Phase >= RaftLearnerReserved {
			a.endLearnerPreparation(ctx, p.observed.Err)
		}
	}
}

func (a *RaftActor) endLearnerPreparation(ctx raftRuntimeContext, err error) {
	p := a.learnerPreparation
	if p == nil {
		return
	}
	a.learnerPreparation = nil
	r := p.observed
	if a.available() == nil {
		r = a.learnerPreparationStatus(p.request.ID)
	}
	r.Index, r.Term = p.index, p.term
	if err != nil && p.index != 0 {
		err = errors.Join(ErrRaftOutcomeUnknown, err)
	}
	r.Err = err
	a.replyLearnerPreparation(ctx, p.sender, r, p.request.public)
}
