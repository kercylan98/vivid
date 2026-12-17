package clusterstore

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

const (
	learnerConfirmationMagic = "VIVIDLC1"
	learnerConfirmationBytes = 128
)

var ErrInvalidLearnerConfirmation = errors.New("invalid learner reservation confirmation")

// learnerConfirmationPacket 只确认已应用的预留，不推进Raft任期、复制位置或成员资格。
// Digest绑定预留完整负载；Request/Term绑定本任Leader的一次询问，不提供认证。
type learnerConfirmationPacket struct {
	group, digest                     [sha256.Size]byte
	from, to, term, request, revision uint64
	applied                           uint64 // 请求为0；响应为接收端已应用位置
	response                          bool
}

func (p learnerConfirmationPacket) valid() bool {
	return p.group != [sha256.Size]byte{} && p.digest != [sha256.Size]byte{} && p.from != 0 && p.to != 0 && p.from != p.to && p.term != 0 && p.request != 0 && p.revision != 0 && (p.response && p.applied >= p.revision || !p.response && p.applied == 0)
}

func encodeLearnerConfirmation(p learnerConfirmationPacket) ([]byte, error) {
	if !p.valid() {
		return nil, ErrInvalidLearnerConfirmation
	}
	data := make([]byte, learnerConfirmationBytes)
	copy(data, learnerConfirmationMagic)
	if p.response {
		data[8] = 1
	}
	copy(data[16:48], p.group[:])
	copy(data[48:80], p.digest[:])
	for i, value := range [...]uint64{p.from, p.to, p.term, p.request, p.revision, p.applied} {
		binary.LittleEndian.PutUint64(data[80+i*8:], value)
	}
	binary.LittleEndian.PutUint32(data[12:], packetChecksum(data))
	return data, nil
}

func decodeLearnerConfirmation(data []byte) (learnerConfirmationPacket, error) {
	if len(data) != learnerConfirmationBytes || string(data[:8]) != learnerConfirmationMagic || data[8] > 1 || data[9] != 0 || data[10] != 0 || data[11] != 0 || binary.LittleEndian.Uint32(data[12:]) != packetChecksum(data) {
		return learnerConfirmationPacket{}, ErrInvalidLearnerConfirmation
	}
	p := learnerConfirmationPacket{response: data[8] == 1}
	copy(p.group[:], data[16:48])
	copy(p.digest[:], data[48:80])
	for i, value := range [...]*uint64{&p.from, &p.to, &p.term, &p.request, &p.revision, &p.applied} {
		*value = binary.LittleEndian.Uint64(data[80+i*8:])
	}
	if !p.valid() {
		return learnerConfirmationPacket{}, ErrInvalidLearnerConfirmation
	}
	return p, nil
}

type learnerConfirmation struct {
	term, request, revision, applied uint64
	digest                           [sha256.Size]byte
}

// RaftRuntimeLearnerConfirmationRequest 查询本任Leader的预留确认，不提供公共加入或接纳入口。
type RaftRuntimeLearnerConfirmationRequest struct{ ID uint64 }

// RaftRuntimeLearnerConfirmation 记录一次应用确认，不保证目标当前存活、日志追平或可接纳。
type RaftRuntimeLearnerConfirmation struct {
	ID, Term, Revision, Applied uint64
	Confirmed                   bool
	Err                         error
}

// confirmLearner 每轮最多询问一个预留，重发保留请求身份；与读取共用每目标一个写出及总额度。
// 确认保存在内存，重启和换届重新询问；不额外创建定时器或后台任务。
func (a *RaftActor) confirmLearner(ctx raftRuntimeContext) {
	if a.node.role != RaftLeader || a.node.termHint > a.node.hard.Term || len(a.store.reservations) == 0 {
		return
	}
	a.learnerNext %= len(a.store.reservations)
	record := a.store.records[a.store.reservations[a.learnerNext]]
	a.learnerNext = (a.learnerNext + 1) % len(a.store.reservations)
	reservation, err := decodeLearnerReservation(record.Value)
	if err != nil {
		a.fail(err)
		return
	}
	id := reservation.ID
	peer := a.node.peers[id]
	if !a.node.bootstrapReplica(id) || a.node.member(id) || peer == nil || peer.snapshot || peer.match < record.Revision || a.readPending[id] != nil || !a.admitWrite(id, learnerConfirmationBytes) {
		return
	}
	digest := sha256.Sum256(record.Value)
	confirmation := a.learnerConfirmations[id]
	if confirmation.term != a.node.hard.Term || confirmation.revision != record.Revision || confirmation.digest != digest {
		if a.node.sequence == ^uint64(0) {
			a.fail(ErrRaftExhausted)
			return
		}
		a.node.sequence++
		confirmation = learnerConfirmation{term: a.node.hard.Term, request: a.node.sequence, revision: record.Revision, digest: digest}
		if a.learnerConfirmations == nil {
			a.learnerConfirmations = make(map[uint64]learnerConfirmation)
		}
		a.learnerConfirmations[id] = confirmation
	}
	if confirmation.applied != 0 {
		return
	}
	a.sendLearnerConfirmation(ctx, learnerConfirmationPacket{group: a.node.cluster, digest: digest, from: a.node.config.NodeID, to: id,
		term: confirmation.term, request: confirmation.request, revision: record.Revision})
}

func (a *RaftActor) sendLearnerConfirmation(ctx raftRuntimeContext, packet learnerConfirmationPacket) {
	if a.readPending[packet.to] != nil || !a.admitWrite(packet.to, learnerConfirmationBytes) {
		return
	}
	data, err := encodeLearnerConfirmation(packet)
	if err != nil {
		a.fail(err)
		return
	}
	a.send(ctx, &raftWrite{peer: packet.to, size: uint64(len(data)), read: true}, data, nil)
}

func (a *RaftActor) receiveLearnerConfirmation(ctx raftRuntimeContext, data []byte) {
	p, err := decodeLearnerConfirmation(data)
	if err != nil || p.group != a.node.cluster || p.to != a.node.config.NodeID || !a.sender(ctx, p.from) || p.term != a.node.hard.Term || a.node.termHint > a.node.hard.Term {
		return
	}
	if p.response {
		confirmation := a.learnerConfirmations[p.from]
		if a.node.role != RaftLeader || !a.node.bootstrapReplica(p.from) || a.node.member(p.from) || p.request != confirmation.request || p.term != confirmation.term || p.revision != confirmation.revision || p.digest != confirmation.digest || p.applied > a.node.hard.Commit {
			return
		}
		confirmation.applied = max(confirmation.applied, p.applied)
		a.learnerConfirmations[p.from] = confirmation
		return
	}
	if !a.node.config.bootstrapping() || a.node.role != RaftFollower || a.node.leader != p.from || !a.node.member(p.from) || a.applied != a.store.Index() || a.applied > a.node.hard.Commit || a.applied < p.revision {
		return
	}
	bootstrap := a.node.config.Bootstrap
	registration, exists := a.store.records[memberRegistrationKey]
	if !exists || registration.Revision < bootstrap.Revision || a.applied < bootstrap.Revision || checkBootstrapRegistration(a.node.config, registration) != nil {
		return
	}
	record, exists := a.store.records[learnerReservationKey(a.node.config.NodeID)]
	if !exists || record.Revision != p.revision || sha256.Sum256(record.Value) != p.digest {
		return
	}
	reservation, err := decodeLearnerReservation(record.Value)
	if err != nil || reservation.Group != p.group || reservation.ID != p.to || reservation.Address != bootstrap.Address || reservation.DataCenter != bootstrap.DataCenter {
		return
	}
	p.from, p.to, p.response, p.applied = p.to, p.from, true, a.applied
	a.sendLearnerConfirmation(ctx, p)
}

func (a *RaftActor) learnerConfirmation(ctx raftRuntimeContext, id uint64) {
	result := RaftRuntimeLearnerConfirmation{ID: id, Err: a.available()}
	if result.Err == nil {
		result.Term = a.node.hard.Term
		confirmation := a.learnerConfirmations[id]
		if a.node.role == RaftLeader && a.node.termHint <= a.node.hard.Term && a.node.bootstrapReplica(id) && !a.node.member(id) && confirmation.term == a.node.hard.Term && confirmation.applied >= confirmation.revision && confirmation.revision != 0 {
			result.Confirmed, result.Revision, result.Applied = true, confirmation.revision, confirmation.applied
		}
	}
	ctx.Reply(result)
}
