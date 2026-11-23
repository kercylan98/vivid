package clusterstore

import (
	"time"

	"github.com/kercylan98/vivid"
)

func (a *RaftActor) prepareIncomingOperation(operation *raftOperation) bool {
	message, ok := operation.request.message.(*RaftWire)
	if !ok || message == nil || a.node == nil || a.available() != nil {
		return false
	}
	storage, _ := a.node.persistenceStorage()
	if storage == nil {
		return false
	}
	packet, err := DecodeRaftPacket(message.Data)
	if err != nil || packet.Type != RaftVoteRequest && packet.Type != RaftAppendRequest {
		return false
	}
	if !a.sender(&operation.context, packet.From) || !a.node.validMessage(packet) {
		return true
	}
	beforeTerm, beforeRole := a.node.hard.Term, a.node.role
	operation.incoming, err = a.node.prepareIncoming(packet)
	if err != nil {
		a.finishReceive(&operation.context, beforeTerm, beforeRole, false, time.Now())
		a.apply(&operation.context)
		a.checkExecutions(&operation.context)
		a.checkReads(&operation.context)
	}
	return true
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
