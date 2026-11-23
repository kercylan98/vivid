package clusterstore

import (
	"time"

	"github.com/kercylan98/vivid"
)

// prepareProposalOperation 在邮箱线程完成校验和准备；仅真实 WAL 及其指标包装使用分离路径。
// 其他内部存储实现继续串行处理，不假设任意包装器都允许后台读写分离。
func (a *RaftActor) prepareProposalOperation(operation *raftOperation) bool {
	if a.node == nil {
		return false
	}
	storage, _ := a.node.proposalStorage()
	if storage == nil {
		return false
	}
	var message RaftRuntimeExecute
	switch m := operation.request.message.(type) {
	case RaftRuntimeExecute:
		message = m
	case *RaftControlRequest:
		if m == nil || m.Operation != RaftControlExecute || !m.valid() || m.Group != a.node.cluster || m.Node != a.opts.Config.NodeID {
			return false
		}
		message, operation.control = RaftRuntimeExecute{Command: m.Command, Timeout: m.Timeout}, true
	default:
		return false
	}
	operation.timeout = message.Timeout
	data, err := a.executionData(&operation.context, message, operation.request.admitted)
	if err == nil {
		operation.proposal, err = a.node.prepareProposal(data)
	}
	if err != nil {
		a.replyExecution(&operation.context, operation.request.sender, RaftRuntimeExecution{Err: err}, operation.control)
		a.checkFailure()
	}
	return true
}

func (a *RaftActor) finishProposalOperation(operation *raftOperation) {
	proposal := operation.proposal
	index, out, err := a.node.advanceProposal(proposal)
	a.proposedExecution(&operation.context, operation.timeout, operation.request.admitted, operation.control,
		RaftRuntimeExecution{Index: index, Term: proposal.hard.Term, Err: err}, out)
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}

func (a *RaftActor) duringProposal(ctx vivid.ActorContext, message vivid.Message) bool {
	q := a.operations
	if q == nil || q.closing || q.active == nil || q.active.proposal == nil {
		return false
	}
	switch m := message.(type) {
	case RaftRuntimeLocalGet:
		a.localGet(ctx, m)
		return true
	case RaftRuntimeLocalLog:
		a.read(ctx, m.After)
		return true
	case *RaftWire:
		if m == nil {
			return true
		}
		// 这里只观察完整普通共识包；快照分块仍由原串行传输流程校验和安装。
		packet, err := DecodeRaftPacket(m.Data)
		if err == nil && a.sender(ctx, packet.From) && a.node.observeProposal(packet) {
			q.status = a.runtimeStatus()
		}
	case raftActorTick:
		if m.lifetime == a.lifetime {
			a.expireExecutions(ctx, time.Now())
			a.expireReads(ctx, time.Now())
		}
	}
	return false
}
