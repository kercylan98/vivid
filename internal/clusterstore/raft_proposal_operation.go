package clusterstore

// prepareProposalOperation 在邮箱线程完成校验和准备；仅真实 WAL 及其指标包装使用分离路径。
// 其他内部存储实现继续串行处理，不假设任意包装器都允许后台读写分离。
func (a *RaftActor) prepareProposalOperation(operation *raftOperation) bool {
	if a.node == nil {
		return false
	}
	storage, _ := a.node.persistenceStorage()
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
		a.replyExecution(&operation.context, operation.request.sender, RaftRuntimeExecution{Err: err}, operation.control, operation.request.admitted)
		a.checkFailure()
	}
	return true
}

func (a *RaftActor) finishProposalOperation(operation *raftOperation) {
	proposal := operation.proposal
	index, out, err := a.node.advanceProposal(proposal)
	a.proposedExecution(&operation.context, operation.timeout, operation.request.admitted, operation.control,
		RaftRuntimeExecution{Index: index, Term: proposal.hard.Term, Err: err}, out, isReplacementRequest(operation.request.message))
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}
