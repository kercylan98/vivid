package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
)

const (
	maxRaftOperations     = 128
	maxRaftOperationBytes = 16 << 20
)

var ErrRaftOperationCapacity = errors.New("raft operation capacity exceeded")

// raftRuntimeContext 只开放共识驱动实际使用的能力，不把可变 ActorContext 带入后台。
type raftRuntimeContext interface {
	System() vivid.ActorSystem
	Ref() vivid.ActorRef
	Sender() vivid.ActorRef
	Scheduler() vivid.Scheduler
	Tell(vivid.ActorRef, vivid.Message)
	Reply(vivid.Message)
}

type raftOperationRequest struct {
	message  vivid.Message
	sender   vivid.ActorRef
	admitted time.Time
	size     uint64
}

type raftOperationReply struct {
	ref     vivid.ActorRef
	message vivid.Message
}

// raftOperationContext 的发送方、调度器和系统均在邮箱线程捕获；回执在完成交接后发布。
type raftOperationContext struct {
	system    vivid.ActorSystem
	ref       vivid.ActorRef
	sender    vivid.ActorRef
	scheduler vivid.Scheduler
	replies   []raftOperationReply
}

func (c *raftOperationContext) System() vivid.ActorSystem   { return c.system }
func (c *raftOperationContext) Ref() vivid.ActorRef         { return c.ref }
func (c *raftOperationContext) Sender() vivid.ActorRef      { return c.sender }
func (c *raftOperationContext) Scheduler() vivid.Scheduler  { return c.scheduler }
func (c *raftOperationContext) Reply(message vivid.Message) { c.Tell(c.sender, message) }
func (c *raftOperationContext) Tell(ref vivid.ActorRef, message vivid.Message) {
	if ref != nil {
		c.replies = append(c.replies, raftOperationReply{ref: ref, message: message})
	}
}

type raftOperation struct {
	request  raftOperationRequest
	context  raftOperationContext
	done     chan struct{}
	err      error
	proposal *raftProposal
	incoming *raftIncoming
	commit   *raftCommit
	term     *raftPersistence
	election *raftElection
	timeout  time.Duration
	control  bool
}

// raftActorOperations 仅由所属邮箱访问。普通后台操作独占核心状态；分离持久化只把 WAL 交给后台。
// 两者均以 done 关闭交接，不能以状态快照或在途指标代替完成。
type raftActorOperations struct {
	active  *raftOperation
	queue   [maxRaftOperations]raftOperationRequest
	head    int
	count   int
	bytes   uint64 // 包含正在运行的请求；不含 Actor 邮箱、出站协议和状态机
	writes  map[*raftWrite]raftWriteDone
	tick    *raftActorTick
	status  RaftRuntimeStatus
	group   [sha256.Size]byte
	closing bool
	control bool // 控制通知与普通请求交替，避免快照连续写出饿死排队请求
}

func (a *RaftActor) OnReceive(ctx vivid.ActorContext) {
	if a.opts.Observation.Enabled() {
		defer a.publishQueuePressure()
	}
	message := ctx.Message()
	q := a.operations
	// 空闲读取不写 WAL，直接沿用消息线程，避免经过排队路径增加调用栈与切换。
	if q != nil && !q.closing && q.status.Err == nil && q.active == nil && q.count == 0 && len(q.writes) == 0 && q.tick == nil && raftReadOnlyOperation(message) {
		a.readOperation(ctx, message)
		q.status = a.runtimeStatus()
		return
	}
	a.operationMessage(ctx, message)
}

func (a *RaftActor) readOperation(ctx vivid.ActorContext, message vivid.Message) {
	switch m := message.(type) {
	case RaftRuntimeGet:
		a.get(ctx, m, time.Now())
	case *RaftControlRequest:
		a.control(ctx, m, time.Now())
	default:
		a.process(ctx, message, time.Now())
		return
	}
	// 空闲入口的已提交状态已经应用，不重复经过写入操作的收尾调用栈。
	a.checkReads(ctx)
	a.checkExecutions(ctx)
	a.checkConfigurationWait(ctx)
}

func (a *RaftActor) operationMessage(ctx vivid.ActorContext, value vivid.Message) {
	switch message := value.(type) {
	case *vivid.OnLaunch:
		if q := a.operations; q != nil && !q.closing {
			return
		}
		a.start(ctx)
		group, _ := RaftControlGroup(a.opts.Config)
		a.operations = &raftActorOperations{status: a.runtimeStatus(), group: group}
	case *vivid.OnKill:
		a.stopOperations(ctx)
	case *vivid.OnKilled:
		if message.Ref.Equals(ctx.Ref()) {
			a.stopOperations(ctx)
		}
	case *raftOperation:
		q := a.operations
		if q != nil && q.active == message {
			a.finishOperation(ctx)
			a.nextOperation(ctx)
		}
	case RaftRuntimeStatusRequest, CoordinationStatusRequest:
		status := RaftRuntimeStatus{Err: ErrRaftRuntimeClosed}
		if q := a.operations; q != nil {
			status = q.status
			status.Busy, status.QueuedOperations, status.QueuedBytes = q.active != nil, q.count, q.bytes
		}
		if _, ok := message.(RaftRuntimeStatusRequest); ok {
			ctx.Reply(status)
		} else if status.Err != nil {
			ctx.Reply(vivid.ErrorCoordinationUnavailable.With(status.Err))
		} else {
			ctx.Reply(vivid.CoordinationStatus{ClusterName: a.opts.Config.GroupID, NodeID: status.ID, Role: vivid.CoordinationRole(status.Role), Term: status.Term, Leader: status.Leader, Commit: status.Commit, Applied: status.Applied, ConfigurationVersion: status.ConfigurationVersion, RegistrationRevision: status.RegistrationRevision, Learner: status.Learner, Joint: status.Joint, Removed: status.Removed, Bootstrapping: status.Bootstrapping})
		}
	default:
		if a.duringPersistence(ctx, message) {
			return
		}
		a.enqueueOperation(ctx, message)
	}
}

func (a *RaftActor) enqueueOperation(ctx vivid.ActorContext, message vivid.Message) {
	q := a.operations
	if q == nil || q.closing || q.status.Err != nil {
		err := ErrRaftRuntimeClosed
		if q != nil && q.status.Err != nil {
			err = q.status.Err
		}
		a.rejectOperation(ctx, message, err)
		return
	}
	// 计时只保留一个通知；写出回执最多每成员两个，不能因普通请求满额而丢失。
	switch m := message.(type) {
	case raftActorTick:
		if m.lifetime == a.lifetime {
			q.tick = &m
		}
		a.nextOperation(ctx)
		return
	case raftWriteDone:
		if m.lifetime == a.lifetime && m.write != nil {
			if q.writes == nil {
				q.writes = make(map[*raftWrite]raftWriteDone)
			}
			q.writes[m.write] = m
		}
		a.nextOperation(ctx)
		return
	}
	size, valid := raftOperationSize(message)
	if !valid {
		return
	}
	if m, ok := message.(RaftRuntimeChangeConfiguration); ok && !validRaftMemberCount(len(m.Voters), len(m.Learners)) {
		a.rejectOperation(ctx, message, ErrInvalidRaftConfigurationRequest)
		return
	}
	count := q.count
	if q.active != nil {
		count++
	}
	if count >= maxRaftOperations || size > maxRaftOperationBytes-q.bytes {
		a.rejectOperation(ctx, message, ErrRaftOperationCapacity)
		return
	}
	// 只在准入成功后复制负载，队列不借用调用方的可变字节。
	switch m := message.(type) {
	case RaftRuntimeChangeConfiguration:
		m.Voters = append([]uint64(nil), m.Voters...)
		m.Learners = append([]uint64(nil), m.Learners...)
		message = m
	case RaftRuntimeExecute:
		m.Command.Value = bytes.Clone(m.Command.Value)
		message = m
	case *RaftControlRequest:
		copy := *m
		copy.Command.Value = bytes.Clone(m.Command.Value)
		message = &copy
	case *RaftWire:
		message = &RaftWire{Data: bytes.Clone(m.Data)}
	case RaftRuntimeRoute:
		if m.Ref != nil {
			m.Ref = m.Ref.Clone()
		}
		message = m
	}
	q.queue[(q.head+q.count)%maxRaftOperations] = raftOperationRequest{message: message, sender: ctx.Sender(), admitted: time.Now(), size: size}
	q.count++
	q.bytes += size
	a.nextOperation(ctx)
}

func raftReadOnlyOperation(message vivid.Message) bool {
	switch m := message.(type) {
	case RaftObservationRequest, RaftRuntimeGet, RaftRuntimeLocalGet, RaftRuntimeLocalLog, RaftRuntimeConfigurationRequest, CoordinationConfigurationRequest, RaftRuntimeLearnerConfirmationRequest, RaftRuntimeBootstrapRequest, RaftRuntimeLearnerPreparationRequest:
		return true
	case *RaftControlRequest:
		return m != nil && (m.Operation == RaftControlLocate || m.Operation == RaftControlGet || m.Operation == RaftControlDiscover || m.Operation == RaftControlValidate)
	}
	return false
}

func raftOperationSize(message vivid.Message) (uint64, bool) {
	switch m := message.(type) {
	case CoordinationReplacementRequest:
		return 0, true
	case RaftRuntimePrepareLearner:
		return uint64(len(m.Address) + len(m.DataCenter)), true
	case RaftRuntimeAdmitLearner:
		return 0, true
	case RaftRuntimeChangeConfiguration:
		return (uint64(len(m.Voters)) + uint64(len(m.Learners))) * 8, true
	case RaftRuntimeExecute:
		return uint64(len(m.Command.Key)) + uint64(len(m.Command.Value)), true
	case *RaftControlRequest:
		if m != nil {
			return uint64(len(m.Key)) + uint64(len(m.Command.Key)) + uint64(len(m.Command.Value)), true
		}
	case *RaftWire:
		if m != nil && len(m.Data) > 0 && len(m.Data) <= maxRaftPacketBytes {
			return uint64(len(m.Data)), true
		}
	case RaftRuntimeGet:
		return uint64(len(m.Key)), true
	case RaftRuntimeLocalGet:
		return uint64(len(m.Key)), true
	case RaftRuntimeRoute:
		if m.Ref != nil {
			return uint64(len(m.Ref.String())), true
		}
		return 0, true
	case RaftObservationRequest, RaftRuntimeCompact, RaftRuntimeLocalLog, RaftRuntimeConfigurationRequest, CoordinationConfigurationRequest:
		return 0, true
	case RaftRuntimeLearnerConfirmationRequest, RaftRuntimeBootstrapRequest, RaftRuntimeLearnerPreparationRequest:
		return 0, true
	}
	return 0, false
}

func (a *RaftActor) nextOperation(ctx vivid.ActorContext) {
	q := a.operations
	advanced := false
	for q.active == nil && !q.closing {
		var request raftOperationRequest
		if q.status.Err != nil {
			a.rejectQueuedOperations(ctx, q.status.Err)
			return
		}
		a.checkConfigurationWait(ctx)
		configuration := !advanced && a.configurationAdvanceReady()
		registration := !advanced && a.registrationAdvanceReady()
		preparation := !advanced && a.learnerPreparationAdvanceReady()
		admission := !advanced && a.learnerAdmissionAdvanceReady()
		replacement := !advanced && a.replacementAdvanceReady()
		control := (configuration || registration || preparation || admission || replacement || q.tick != nil || len(q.writes) != 0) && (q.count == 0 || !q.control)
		if control && registration {
			request.message, advanced = raftRegistrationAdvance{}, true
		} else if control && configuration {
			request.message, advanced = raftConfigurationAdvance{}, true
		} else if control && preparation {
			request.message, advanced = raftLearnerPreparationAdvance{}, true
		} else if control && admission {
			request.message, advanced = raftLearnerAdmissionAdvance{}, true
		} else if control && replacement {
			request.message, advanced = raftReplacementAdvance{}, true
		} else if control && q.tick != nil {
			request.message, q.tick = *q.tick, nil
		} else if control {
			for key, message := range q.writes {
				request.message = message
				delete(q.writes, key)
				break
			}
		} else if q.count != 0 {
			request = q.queue[q.head]
			q.queue[q.head] = raftOperationRequest{}
			q.head, q.count = (q.head+1)%maxRaftOperations, q.count-1
		} else {
			return
		}
		q.control = control
		operation := &raftOperation{request: request, done: make(chan struct{}), context: raftOperationContext{system: ctx.System(), ref: ctx.Ref(), sender: request.sender, scheduler: ctx.Scheduler()}}
		if err := request.expired(); err != nil {
			q.bytes -= request.size
			a.rejectOperation(&operation.context, request.message, err, request.admitted)
			a.flushOperation(&operation.context)
			continue
		}
		if sample, observe := request.message.(RaftObservationRequest); observe {
			// 在启动下一后台操作前采样，不能从后台读取邮箱线程的排队状态。
			q.bytes -= request.size
			operation.context.Reply(a.observation(sample.NodeID))
			a.flushOperation(&operation.context)
			continue
		}
		q.active = operation
		prepared := a.prepareReplacementOperation(operation) || a.prepareReplacementAdvance(operation) || a.prepareLearnerOperation(operation) || a.prepareRegistrationOperation(operation) || a.prepareConfigurationOperation(operation) || a.prepareProposalOperation(operation) || a.prepareWireOperation(operation) || a.prepareCampaignOperation(operation)
		if prepared && operation.persistence() == nil {
			q.active = nil
			q.bytes -= request.size
			a.checkConfigurationWait(&operation.context)
			q.status = a.runtimeStatus()
			a.flushOperation(&operation.context)
			continue
		}
		if operation.persistence() != nil {
			q.status = a.runtimeStatus()
		}
		go func() {
			completed := false
			defer func() {
				if value := recover(); value != nil {
					operation.err = fmt.Errorf("raft operation panic: %v", value)
				} else if !completed {
					operation.err = errors.New("raft operation exited before completion")
				}
				close(operation.done)
				operation.context.system.Tell(operation.context.ref, operation)
			}()
			if persistence := operation.persistence(); persistence != nil {
				persistence.persist()
			} else {
				a.process(&operation.context, request.message, request.admitted)
			}
			completed = true
		}()
	}
}

func (r raftOperationRequest) expired() error {
	var timeout time.Duration
	var execution bool
	switch m := r.message.(type) {
	case CoordinationReplacementRequest:
		return replacementRequestExpired(m, r.admitted)
	case RaftRuntimePrepareLearner:
		if m.Timeout >= 0 && time.Since(r.admitted) >= configurationWaitTimeout(m.Timeout) {
			return ErrRaftExecutionTimeout
		}
		return nil
	case RaftRuntimeAdmitLearner:
		if m.Timeout >= 0 && time.Since(r.admitted) >= configurationWaitTimeout(m.Timeout) {
			return ErrRaftConfigurationTimeout
		}
		return nil
	case RaftRuntimeChangeConfiguration:
		if m.Timeout >= 0 && time.Since(r.admitted) >= configurationWaitTimeout(m.Timeout) {
			return ErrRaftConfigurationTimeout
		}
		return nil
	case RaftRuntimeExecute:
		timeout, execution = m.Timeout, true
	case RaftRuntimeGet:
		timeout = m.Timeout
	case *RaftControlRequest:
		if m.Operation != RaftControlExecute && m.Operation != RaftControlGet && m.Operation != RaftControlValidate {
			return nil
		}
		timeout, execution = m.Timeout, m.Operation == RaftControlExecute
	default:
		return nil
	}
	if timeout < 0 {
		return nil // 原准入校验负责返回非法参数。
	}
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	if time.Since(r.admitted) < timeout {
		return nil
	}
	if execution {
		return ErrRaftExecutionTimeout
	}
	return ErrRaftReadTimeout
}

func (a *RaftActor) finishOperation(ctx vivid.ActorContext) {
	q, operation := a.operations, a.operations.active
	<-operation.done
	q.active = nil
	q.bytes -= operation.request.size
	if operation.proposal != nil && operation.err == nil {
		switch operation.request.message.(type) {
		case RaftRuntimePrepareLearner, raftLearnerPreparationAdvance:
			a.finishLearnerOperation(operation)
		case raftRegistrationAdvance:
			a.finishRegistrationOperation(operation)
		case RaftRuntimeChangeConfiguration, RaftRuntimeAdmitLearner, raftConfigurationAdvance, raftLearnerAdmissionAdvance, raftReplacementAdvance:
			a.finishConfigurationOperation(operation)
		default:
			a.finishProposalOperation(operation)
		}
	}
	if (operation.incoming != nil || operation.term != nil) && operation.err == nil {
		a.finishIncomingOperation(operation)
	}
	if operation.commit != nil && operation.err == nil {
		a.finishCommitOperation(operation)
	}
	if operation.election != nil && operation.err == nil {
		a.finishElectionOperation(operation)
	}
	if operation.err != nil {
		a.fail(operation.err)
		found := false
		switch operation.request.message.(type) {
		case RaftRuntimePrepareLearner, raftLearnerPreparationAdvance:
			a.endLearnerPreparation(&operation.context, operation.err)
			found = true
		}
		switch operation.request.message.(type) {
		case RaftRuntimeChangeConfiguration, RaftRuntimeAdmitLearner, raftConfigurationAdvance, raftLearnerAdmissionAdvance, raftReplacementAdvance:
			a.endConfigurationWait(&operation.context, operation.err)
			found = true
		}
		for _, reply := range operation.context.replies {
			found = found || operation.request.sender != nil && reply.ref.Equals(operation.request.sender)
		}
		if !found {
			a.rejectOperation(&operation.context, operation.request.message, errors.Join(ErrRaftOutcomeUnknown, operation.err))
		}
		a.checkExecutions(&operation.context)
		a.checkReads(&operation.context)
	}
	a.checkConfigurationWait(&operation.context)
	q.status = a.runtimeStatus()
	a.flushOperation(&operation.context)
}

func (a *RaftActor) flushOperation(ctx *raftOperationContext) {
	system := ctx.system.(raftTransportSystem)
	for _, reply := range ctx.replies {
		system.ResolveMailbox(reply.ref).Enqueue(mailbox.NewEnvelop(false, ctx.ref, reply.ref, reply.message))
	}
	ctx.replies = nil
}

func (a *RaftActor) stopOperations(ctx vivid.ActorContext) {
	q := a.operations
	if q == nil {
		a.close()
		return
	}
	q.closing = true
	if q.active != nil {
		// Stop 的调用方仍可独立超时；WAL 与 Raft 状态须等真实 I/O 完成后才能释放。
		a.finishOperation(ctx)
	}
	a.rejectQueuedOperations(ctx, ErrRaftRuntimeClosed)
	a.close()
	a.checkExecutions(ctx)
	a.checkReads(ctx)
	a.checkConfigurationWait(ctx)
	q.status = a.runtimeStatus()
}

func (a *RaftActor) rejectQueuedOperations(ctx vivid.ActorContext, err error) {
	q := a.operations
	for q.count != 0 {
		request := q.queue[q.head]
		q.queue[q.head] = raftOperationRequest{}
		q.head, q.count = (q.head+1)%maxRaftOperations, q.count-1
		q.bytes -= request.size
		captured := &raftOperationContext{system: ctx.System(), ref: ctx.Ref(), sender: request.sender}
		a.rejectOperation(captured, request.message, err, request.admitted)
		a.flushOperation(captured)
	}
	q.writes, q.tick = nil, nil
}

func (a *RaftActor) rejectOperation(ctx raftRuntimeContext, message vivid.Message, err error, started ...time.Time) {
	switch m := message.(type) {
	case RaftObservationRequest:
		ctx.Reply(vivid.ErrorCoordinationUnavailable.With(err))
	case CoordinationReplacementRequest:
		a.replyReplacementExecution(ctx, ctx.Sender(), RaftRuntimeExecution{Err: err})
	case RaftRuntimePrepareLearner:
		a.replyLearnerPreparation(ctx, ctx.Sender(), RaftRuntimeLearnerPreparation{ID: m.ID, Err: err}, m.public)
	case RaftRuntimeLearnerPreparationRequest:
		a.replyLearnerPreparation(ctx, ctx.Sender(), RaftRuntimeLearnerPreparation{ID: m.ID, Err: err}, m.public)
	case RaftRuntimeBootstrapRequest:
		ctx.Reply(RaftRuntimeBootstrap{Err: err})
	case RaftRuntimeAdmitLearner:
		replyConfiguration(ctx, ctx.Sender(), RaftRuntimeConfigurationResult{Err: err}, m.public)
	case RaftRuntimeConfigurationRequest:
		ctx.Reply(RaftRuntimeConfiguration{Err: err})
	case CoordinationConfigurationRequest:
		ctx.Reply(vivid.ErrorCoordinationUnavailable.With(err))
	case RaftRuntimeChangeConfiguration:
		replyConfiguration(ctx, ctx.Sender(), RaftRuntimeConfigurationResult{Err: err}, m.public)
	case RaftRuntimeExecute:
		if errors.Is(err, ErrRaftOperationCapacity) {
			err = ErrRaftExecutionCapacity
		}
		a.replyExecution(ctx, ctx.Sender(), RaftRuntimeExecution{Err: err}, false, started...)
	case RaftRuntimeGet, RaftRuntimeLocalGet:
		if errors.Is(err, ErrRaftOperationCapacity) {
			err = ErrRaftReadCapacity
		}
		if _, local := message.(RaftRuntimeLocalGet); local {
			ctx.Reply(RaftRuntimeRecord{Err: err})
		} else {
			a.replyRead(ctx, ctx.Sender(), RaftRuntimeRecord{Err: err}, 0, started...)
		}
	case RaftRuntimeCompact, RaftRuntimeRoute:
		ctx.Reply(RaftRuntimeResult{Err: err})
	case RaftRuntimeLocalLog:
		ctx.Reply(RaftRuntimeLog{Err: err})
	case RaftRuntimeLearnerConfirmationRequest:
		ctx.Reply(RaftRuntimeLearnerConfirmation{ID: m.ID, Err: err})
	case *RaftControlRequest:
		if m == nil {
			return
		}
		var group [sha256.Size]byte
		if q := a.operations; q != nil {
			group = q.group
		} else {
			group, _ = RaftControlGroup(a.opts.Config)
		}
		response := &RaftControlResponse{Group: group, Node: a.opts.Config.NodeID, Operation: m.Operation}
		if q := a.operations; q != nil {
			response.Role, response.Leader, response.Term = q.status.Role, q.status.Leader, q.status.Term
		}
		if !m.valid() || m.Group != group || m.Node != response.Node && !(m.Operation == RaftControlDiscover && m.Node == 0) {
			err = ErrInvalidRaftControl
		}
		if errors.Is(err, ErrRaftOperationCapacity) {
			if m.Operation == RaftControlGet || m.Operation == RaftControlValidate {
				err = ErrRaftReadCapacity
			} else {
				err = ErrRaftExecutionCapacity
			}
		}
		if response.Operation < RaftControlLocate || response.Operation > RaftControlValidate {
			response.Operation = RaftControlLocate
		}
		if m.Operation == RaftControlExecute || m.Operation == RaftControlGet || m.Operation == RaftControlValidate {
			a.observeRequest(m.Operation == RaftControlExecute, m.Operation, err, false, started...)
		}
		response.code = controlError(err)
		ctx.Reply(response)
	}
}
