package clusterstore

import (
	"errors"
	"time"

	"github.com/kercylan98/vivid"
)

type CoordinationReplacementRequest struct {
	Request vivid.CoordinationMemberReplacement
}
type raftReplacementAdvance struct{}

func (a *RaftActor) replacementCommand(request vivid.CoordinationMemberReplacement) (Command, error) {
	if err := request.Validate(); err != nil {
		return Command{}, ErrInvalidRaftConfigurationRequest
	}
	if err := a.available(); err != nil {
		return Command{}, err
	}
	if a.node.role != RaftLeader {
		return Command{}, ErrRaftNotLeader
	}
	if a.configurationWait != nil {
		return Command{}, ErrRaftConfigurationInProgress
	}
	p := a.node.configuration
	if p != nil && (p.jointIndex != 0 || p.pendingAdmission != nil) {
		return Command{}, ErrRaftConfigurationInProgress
	}
	_, revision, err := a.store.replacement()
	if err != nil {
		return Command{}, err
	}
	if revision != request.ExpectedRevision {
		return Command{}, ErrRaftConfigurationConflict
	}
	r := memberReplacement{cancelled: request.Cancel}
	if !request.Cancel {
		r.base = a.node.config
		if p != nil {
			r.base = p.stable
		}
		r.oldID, r.learnerID = request.OldID, request.LearnerID
		_, r.reservationRevision, err = a.store.LearnerReservation(r.learnerID)
		if err != nil || r.reservationRevision == 0 || a.node.configuration.admission(r.learnerID) != nil && !r.base.member(r.learnerID) {
			return Command{}, ErrRaftConfigurationConflict
		}
		if _, err = decodeMemberReplacement(r.encode()); err != nil {
			return Command{}, ErrRaftConfigurationConflict
		}
		if !a.validPlacement(r.target().Voters) {
			return Command{}, ErrInvalidRaftConfigurationRequest
		}
	}
	return Command{Operation: SetMemberReplacement, Key: memberReplacementKey, ExpectedRevision: revision, Value: r.encode()}, nil
}

func (a *RaftActor) prepareReplacementOperation(operation *raftOperation) bool {
	m, ok := operation.request.message.(CoordinationReplacementRequest)
	if !ok {
		return false
	}
	command, err := a.replacementCommand(m.Request)
	var data []byte
	if err == nil {
		data, err = a.executionData(&operation.context, RaftRuntimeExecute{Command: command, Timeout: m.Request.Timeout}, operation.request.admitted)
	}
	if err == nil {
		operation.proposal, err = a.node.prepareProposal(data)
	}
	operation.timeout = m.Request.Timeout
	if err != nil {
		a.replyReplacementExecution(&operation.context, operation.request.sender, RaftRuntimeExecution{Err: err})
		a.checkFailure()
	}
	return true
}

// replacementAdvanceReady 不追加轮询记录；追平或正式配置变化后才重新尝试准备。
func (a *RaftActor) replacementAdvanceReady() bool {
	if a.available() != nil || a.node.role != RaftLeader || a.configurationWait != nil || a.applied != a.node.hard.Commit {
		return false
	}
	// 等待在途命令提交，避免已接纳的取消或修正尚未应用就启动联合阶段。
	last, err := a.storage.LastIndex()
	if err != nil || last != a.node.hard.Commit {
		return false
	}
	status := a.replacementStatus()
	if status == nil || status.Phase != vivid.CoordinationReplacementWaitingCatchup {
		return false
	}
	r, _, _ := a.store.replacement()
	target := r.target()
	if !a.validPlacement(target.Voters) {
		return false
	}
	_, err = a.node.configurationData(target.Voters, target.Learners)
	return err == nil
}

func (a *RaftActor) prepareReplacementAdvance(operation *raftOperation) bool {
	if _, ok := operation.request.message.(raftReplacementAdvance); !ok {
		return false
	}
	if !a.replacementAdvanceReady() {
		return true
	}
	r, _, _ := a.store.replacement()
	target := r.target()
	data, err := a.node.configurationData(target.Voters, target.Learners)
	if err == nil {
		operation.proposal, err = a.node.prepareConfigurationEntry(RaftEntryConfiguration, data)
	}
	if err != nil {
		a.checkFailure()
	}
	return true
}

func (a *RaftActor) replyReplacementExecution(ctx raftRuntimeContext, sender vivid.ActorRef, result RaftRuntimeExecution) {
	err := result.Err
	if err == nil {
		err = result.Result.Err
		if err == nil && !result.Result.Applied {
			err = ErrRaftConfigurationConflict
		}
	}
	if err != nil {
		mapped := coordinationConfigurationError(err)
		if errors.Is(err, ErrRaftOutcomeUnknown) {
			mapped = &vivid.CoordinationChangeError{Index: result.Index, Term: result.Term, Err: mapped}
		}
		ctx.Tell(sender, mapped)
		return
	}
	ctx.Tell(sender, *a.replacementStatus())
}

func replacementRequestExpired(request CoordinationReplacementRequest, admitted time.Time) error {
	if request.Request.Timeout >= 0 && time.Since(admitted) >= configurationWaitTimeout(request.Request.Timeout) {
		return ErrRaftExecutionTimeout
	}
	return nil
}
