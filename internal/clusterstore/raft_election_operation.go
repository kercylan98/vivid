package clusterstore

import "time"

func (a *RaftActor) prepareCampaignOperation(operation *raftOperation) bool {
	message, ok := operation.request.message.(raftActorTick)
	if !ok || a.node == nil || message.lifetime != a.lifetime || a.available() != nil {
		return false
	}
	storage, _ := a.node.persistenceStorage()
	now := time.Now()
	if storage == nil || a.node.role == RaftLeader || !a.node.quorum().voter(a.node.config.NodeID) || now.Before(a.electionDeadline) {
		return false
	}
	a.expireExecutions(&operation.context, now)
	if err := a.transfer.Expire(now); err != nil {
		a.fail(err)
	} else {
		var err error
		operation.election, err = a.node.prepareCampaign()
		if err != nil {
			a.fail(err)
		}
	}
	if operation.election == nil {
		a.apply(&operation.context)
		a.checkExecutions(&operation.context)
		a.checkReads(&operation.context)
	}
	return true
}

func (a *RaftActor) finishElectionOperation(operation *raftOperation) {
	beforeTerm, beforeRole := a.node.hard.Term, a.node.role
	if a.operations.closing {
		operation.election.revoked = true
	}
	out, err := a.node.advanceElection(operation.election)
	if err == nil {
		a.messages(&operation.context, out)
	} else {
		a.fail(err)
	}
	now := time.Now()
	a.finishReceive(&operation.context, beforeTerm, beforeRole, false, now)
	if operation.election.campaign && !a.operations.closing {
		a.resetElection(now)
		a.schedule(&operation.context)
	}
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}
