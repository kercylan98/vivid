package clusterstore

import (
	"time"

	"github.com/kercylan98/vivid"
)

func (a *RaftActor) prepareWireOperation(operation *raftOperation) bool {
	message, ok := operation.request.message.(*RaftWire)
	if !ok || message == nil || a.node == nil || a.available() != nil {
		return false
	}
	storage, _ := a.node.persistenceStorage()
	if storage == nil {
		return false
	}
	packet, err := DecodeRaftPacket(message.Data)
	if err != nil || packet.Type != RaftVoteRequest && packet.Type != RaftAppendRequest && packet.Type != RaftAppendResponse {
		return false
	}
	if !a.sender(&operation.context, packet.From) || !a.node.validMessage(packet) {
		return true
	}
	if packet.Type == RaftAppendResponse && (packet.Term != a.node.hard.Term || a.node.termHint > a.node.hard.Term) {
		return false // 新任期应答仍沿用通用任期转换，不能在此绕过持久化。
	}
	beforeTerm, beforeRole := a.node.hard.Term, a.node.role
	if packet.Type == RaftAppendResponse {
		var out []RaftMessage
		operation.commit, out, err = a.node.prepareCommit(packet)
		if err == nil {
			a.messages(&operation.context, out)
		}
	} else {
		operation.incoming, err = a.node.prepareIncoming(packet)
	}
	if operation.persistence() == nil {
		a.finishReceive(&operation.context, beforeTerm, beforeRole, false, time.Now())
		a.apply(&operation.context)
		a.checkExecutions(&operation.context)
		a.checkReads(&operation.context)
	}
	return true
}

func (a *RaftActor) finishCommitOperation(operation *raftOperation) {
	beforeTerm, beforeRole := a.node.hard.Term, a.node.role
	out, err := a.node.advanceCommitSave(operation.commit)
	if err == nil {
		a.messages(&operation.context, out)
	}
	a.finishReceive(&operation.context, beforeTerm, beforeRole, false, time.Now())
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}

func (a *RaftActor) finishIncomingOperation(operation *raftOperation) {
	beforeTerm, beforeRole := a.node.hard.Term, a.node.role
	out, err := a.node.advanceIncoming(operation.incoming)
	activity := err == nil && len(out) == 1 && operation.incoming.activity
	if err == nil {
		a.messages(&operation.context, out)
	}
	a.finishReceive(&operation.context, beforeTerm, beforeRole, activity, time.Now())
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}

func (operation *raftOperation) persistence() *raftPersistence {
	if operation.proposal != nil {
		return &operation.proposal.raftPersistence
	}
	if operation.incoming != nil {
		return &operation.incoming.raftPersistence
	}
	if operation.commit != nil {
		return &operation.commit.raftPersistence
	}
	return nil
}

func (a *RaftActor) duringPersistence(ctx vivid.ActorContext, message vivid.Message) bool {
	q := a.operations
	if q == nil || q.closing || q.active == nil || q.active.persistence() == nil {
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
		if err == nil && a.sender(ctx, packet.From) && a.node.observePersistence(packet) {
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
