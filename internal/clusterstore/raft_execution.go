package clusterstore

import (
	"errors"
	"time"

	"github.com/kercylan98/vivid"
)

var (
	ErrRaftOutcomeUnknown    = errors.New("raft command outcome is unknown")
	ErrRaftExecutionTimeout  = errors.New("raft execution wait timed out")
	ErrRaftExecutionCapacity = errors.New("raft execution wait capacity exceeded")
	ErrInvalidRaftExecution  = errors.New("invalid raft execution request")
)

// RaftRuntimeExecute 等待当前 Leader 将命令提交并执行，不自动转发或重试。
// Timeout 为 0 时等待 5 秒，负值无效；预算包含运行时内部排队，不能打断在途存储。
// 消息及 Command.Value 在接纳前不可修改，外层 Ask 的超时不会撤销已接纳命令。
type RaftRuntimeExecute struct {
	Command Command
	Timeout time.Duration
}

// RaftRuntimeExecution 的 Err 为 nil 时，Result 是该条已提交命令的实际执行结果。
// CAS 冲突表现为 Result.Applied=false；容量不足由 Result.Err 返回。
// ErrRaftOutcomeUnknown 表示命令可能已生效，不可当作失败后盲目重试；Index/Term 只标识本次日志。
type RaftRuntimeExecution struct {
	Index, Term uint64
	Result      Result
	Err         error
}

type raftExecutionWait struct {
	started     time.Time
	sender      vivid.ActorRef
	term        uint64
	deadline    time.Time
	control     bool
	replacement bool
}

func (a *RaftActor) execute(ctx raftRuntimeContext, message RaftRuntimeExecute, now time.Time) {
	a.executeRequest(ctx, message, now, false)
}

func (a *RaftActor) executeRequest(ctx raftRuntimeContext, message RaftRuntimeExecute, now time.Time, control bool) {
	data, err := a.executionData(ctx, message, now)
	if err != nil {
		a.replyExecution(ctx, ctx.Sender(), RaftRuntimeExecution{Err: err}, control, now)
		return
	}
	result := RaftRuntimeExecution{Term: a.node.hard.Term}
	var out []RaftMessage
	result.Index, out, result.Err = a.node.Propose(data)
	a.proposedExecution(ctx, message.Timeout, now, control, result, out, false)
}

func (a *RaftActor) executionData(ctx raftRuntimeContext, message RaftRuntimeExecute, now time.Time) ([]byte, error) {
	err := a.available()
	if err == nil && (message.Timeout < 0 || ctx.Sender() == nil) {
		err = ErrInvalidRaftExecution
	}
	if err == nil && a.node.role != RaftLeader {
		err = ErrRaftNotLeader
	}
	if err == nil && len(a.executions) >= a.opts.MaxPendingExecutions {
		a.expireExecutions(ctx, now)
		if len(a.executions) >= a.opts.MaxPendingExecutions {
			err = ErrRaftExecutionCapacity
		}
	}
	if err != nil {
		return nil, err
	}
	if message.Command.Operation == RegisterMembers && len(a.registration) != 0 && validMemberRegistration(message.Command.Value) && !extendsMemberRegistration(a.registration, message.Command.Value) {
		return nil, ErrMemberRegistrationConflict
	}
	if message.Command.Operation == ReserveLearner {
		if err := checkLearnerReservationIdentity(a.node.config, message.Command.Value); err != nil {
			return nil, err
		}
	}
	data, err := EncodeCommand(message.Command)
	if err == nil && len(data) == 0 {
		err = ErrInvalidCommand
	}
	return data, err
}

func (a *RaftActor) proposedExecution(ctx raftRuntimeContext, timeout time.Duration, now time.Time, control bool, result RaftRuntimeExecution, out []RaftMessage, replacement bool) {
	if result.Err != nil {
		// I/O 失败可能已落盘；广播失败也可能发生在本地保存或提交之后。
		rejected := result.Index == 0 && (errors.Is(result.Err, ErrRaftCapacity) || errors.Is(result.Err, ErrJournalCapacity) || errors.Is(result.Err, ErrInvalidRaftUpdate) || errors.Is(result.Err, ErrRaftExhausted))
		if !rejected {
			result.Err = errors.Join(ErrRaftOutcomeUnknown, result.Err)
		}
		a.replyExecutionKind(ctx, ctx.Sender(), result, control, replacement, now)
		a.checkFailure()
		return
	}
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	if a.executions == nil {
		a.executions = make(map[uint64]raftExecutionWait)
	}
	a.executions[result.Index] = raftExecutionWait{started: now, sender: ctx.Sender(), term: result.Term, deadline: now.Add(timeout), control: control, replacement: replacement}
	a.executionTerm = result.Term
	a.messages(ctx, out)
	a.checkFailure()
}

func (a *RaftActor) appliedExecution(ctx raftRuntimeContext, entry RaftEntry, result Result, now time.Time) {
	wait, exists := a.executions[entry.Index]
	if !exists {
		return
	}
	response := RaftRuntimeExecution{Index: entry.Index, Term: wait.term, Result: result}
	// 配置和共识空操作只消费位置，不能替代所等待业务命令的执行结果。
	if wait.term != entry.Term || entry.Type != RaftEntryNormal || len(entry.Data) == 0 {
		response.Err = ErrRaftOutcomeUnknown
	} else if !now.Before(wait.deadline) {
		response.Err = errors.Join(ErrRaftOutcomeUnknown, ErrRaftExecutionTimeout)
	}
	if response.Err != nil {
		response.Result = Result{}
	}
	delete(a.executions, entry.Index)
	a.replyExecutionKind(ctx, wait.sender, response, wait.control, wait.replacement, wait.started)
}

func (a *RaftActor) expireExecutions(ctx raftRuntimeContext, now time.Time) {
	for index, wait := range a.executions {
		if !now.Before(wait.deadline) {
			a.endExecution(ctx, index, wait, ErrRaftExecutionTimeout)
		}
	}
}

func (a *RaftActor) checkExecutions(ctx raftRuntimeContext) {
	if len(a.executions) == 0 {
		return
	}
	err := a.available()
	if err == nil && (a.node.role != RaftLeader || a.node.hard.Term != a.executionTerm) {
		err = ErrRaftNotLeader
	}
	if err == nil {
		return
	}
	for index, wait := range a.executions {
		a.endExecution(ctx, index, wait, err)
	}
}

func (a *RaftActor) endExecution(ctx raftRuntimeContext, index uint64, wait raftExecutionWait, err error) {
	delete(a.executions, index)
	a.replyExecutionKind(ctx, wait.sender, RaftRuntimeExecution{Index: index, Term: wait.term, Err: errors.Join(ErrRaftOutcomeUnknown, err)}, wait.control, wait.replacement, wait.started)
}

func isReplacementRequest(message vivid.Message) bool {
	_, ok := message.(CoordinationReplacementRequest)
	return ok
}
func (a *RaftActor) replyExecutionKind(ctx raftRuntimeContext, sender vivid.ActorRef, result RaftRuntimeExecution, control, replacement bool, started ...time.Time) {
	if replacement {
		a.replyReplacementExecution(ctx, sender, result)
	} else {
		a.replyExecution(ctx, sender, result, control, started...)
	}
}
