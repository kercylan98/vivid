package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
	"time"
)

const (
	learnerAdmissionMagic    = "VIVIDLA1"
	learnerAdmissionHeader   = 8 + 8*4 + 4
	maxLearnerAdmissionBytes = learnerAdmissionHeader + raftConfigurationChangeBytes + maxRaftMembers*8 + learnerReservationHeader + maxMemberAddressBytes + maxMemberDataCenterBytes
)

var ErrRaftLearnerUnconfirmed = errors.New("raft learner reservation has not been confirmed in this term")

func (n *RaftNode) bootstrapping() bool {
	return n.config.bootstrapping() && n.configuration.admission(n.config.NodeID) == nil
}

func bootstrapStorage(config RaftConfig, p *raftConfigurationProgress) bool {
	return config.bootstrapping() && p.admission(config.NodeID) == nil
}

// raftLearnerAdmission 只追加一个非投票成员；投票集合固定，角色在记录提交后生效。
// 预留与应用确认只提供可信组内的接纳依据，不提供认证或独立可验证的多数派证书。
type raftLearnerAdmission struct {
	change                           raftConfigurationChange
	reservation                      LearnerReservation
	revision, term, request, applied uint64
	index                            uint64 // 来源日志位置，单独保存在检查点中
}

func (r raftLearnerAdmission) encode() []byte {
	change := r.change.encode()
	data := make([]byte, 0, learnerAdmissionHeader+len(change)+learnerReservationHeader+len(r.reservation.Address)+len(r.reservation.DataCenter))
	data = append(data, learnerAdmissionMagic...)
	for _, value := range []uint64{r.revision, r.term, r.request, r.applied} {
		data = binary.LittleEndian.AppendUint64(data, value)
	}
	data = binary.LittleEndian.AppendUint32(data, uint32(len(change)))
	data = append(data, change...)
	return append(data, r.reservation.encode()...)
}

func decodeLearnerAdmission(data []byte) (raftLearnerAdmission, error) {
	if len(data) < learnerAdmissionHeader+raftConfigurationChangeBytes+learnerReservationHeader || len(data) > maxLearnerAdmissionBytes || string(data[:8]) != learnerAdmissionMagic {
		return raftLearnerAdmission{}, ErrInvalidRaftConfigurationChange
	}
	size := uint64(binary.LittleEndian.Uint32(data[40:]))
	if size < raftConfigurationChangeBytes || size > raftConfigurationChangeBytes+maxRaftMembers*8 || size > uint64(len(data)-learnerAdmissionHeader) {
		return raftLearnerAdmission{}, ErrInvalidRaftConfigurationChange
	}
	r := raftLearnerAdmission{revision: binary.LittleEndian.Uint64(data[8:]), term: binary.LittleEndian.Uint64(data[16:]), request: binary.LittleEndian.Uint64(data[24:]), applied: binary.LittleEndian.Uint64(data[32:])}
	var err error
	r.change, err = decodeRaftConfigurationChange(data[learnerAdmissionHeader : learnerAdmissionHeader+int(size)])
	if err != nil {
		return raftLearnerAdmission{}, err
	}
	r.reservation, err = decodeLearnerReservation(data[learnerAdmissionHeader+int(size):])
	if err != nil || r.revision <= r.reservation.RegistrationRevision || r.term == 0 || r.request == 0 || r.applied < r.revision {
		return raftLearnerAdmission{}, ErrInvalidRaftConfigurationChange
	}
	return r, nil
}

func (p *raftConfigurationProgress) admission(id uint64) *raftLearnerAdmission {
	if p == nil {
		return nil
	}
	for i := range p.admitted {
		if p.admitted[i].reservation.ID == id {
			return &p.admitted[i]
		}
	}
	return nil
}

func supportsRaftConfiguration(initial RaftConfig, p *raftConfigurationProgress, voters, learners []uint64) bool {
	for _, members := range [][]uint64{voters, learners} {
		for _, id := range members {
			if !initial.member(id) && p.admission(id) == nil {
				return false
			}
		}
	}
	return true
}

func (r raftLearnerAdmission) check(initial RaftConfig, current RaftConfig) error {
	if err := r.change.checkConfiguration(current); err != nil {
		return err
	}
	if err := checkLearnerReservationIdentity(initial, r.reservation.encode()); err != nil {
		return err
	}
	if current.member(r.reservation.ID) || !slices.Equal(r.change.Voters, current.Voters) || len(r.change.Learners) != len(current.Learners)+1 {
		return ErrRaftConfigurationConflict
	}
	learners := append(slices.Clone(current.Learners), r.reservation.ID)
	slices.Sort(learners)
	if !slices.Equal(learners, r.change.Learners) {
		return ErrRaftConfigurationConflict
	}
	return nil
}

func checkAdmissionStore(config RaftConfig, store *Store, r raftLearnerAdmission) error {
	if err := checkStoreRegistration(config, store); err != nil {
		return err
	}
	return checkAdmissionBinding(config, store, r)
}

func checkAdmissionBinding(config RaftConfig, store *Store, r raftLearnerAdmission) error {
	if err := checkLearnerReservationIdentity(config, r.reservation.encode()); err != nil {
		return err
	}
	record, exists := store.records[learnerReservationKey(r.reservation.ID)]
	if !exists || record.Revision != r.revision || !bytes.Equal(record.Value, r.reservation.encode()) || store.Index() < r.revision {
		return ErrRaftIdentity
	}
	if config.Bootstrap != nil && config.NodeID == r.reservation.ID && (config.Bootstrap.Address != r.reservation.Address || config.Bootstrap.DataCenter != r.reservation.DataCenter || store.Index() < config.Bootstrap.Revision) {
		return ErrRaftIdentity
	}
	return nil
}

// RaftRuntimeAdmitLearner 只接纳已登记并在本任确认应用预留的目标，不更改投票集合。
// 内部直接入口在未确认时拒绝；公共请求可在同一配置管理名额内等待确认。
type RaftRuntimeAdmitLearner struct {
	ID, ExpectedVersion uint64
	Timeout             time.Duration
	reservationRevision uint64
	public              bool
	current             bool // 运维入口在串行处理时绑定当前预留与配置，不由调用方拼装协议版本。
}

func NewClusterNodeAdmission(id uint64, timeout time.Duration) RaftRuntimeAdmitLearner {
	return RaftRuntimeAdmitLearner{ID: id, Timeout: timeout, public: true, current: true}
}

func NewCoordinationLearnerAdmission(r CoordinationLearnerAdmission) RaftRuntimeAdmitLearner {
	return RaftRuntimeAdmitLearner{ID: r.ID, ExpectedVersion: r.ExpectedVersion, Timeout: r.Timeout, reservationRevision: r.ReservationRevision, public: true}
}

type raftLearnerAdmissionAdvance struct{}

// learnerAdmissionAdvanceReady 只提示有确认可消费，完整依据在串行提案边界再次校验。
func (a *RaftActor) learnerAdmissionAdvanceReady() bool {
	w := a.configurationWait
	if w == nil || w.admission == nil || w.result.Index != 0 || a.available() != nil || a.node.role != RaftLeader {
		return false
	}
	c := a.learnerConfirmations[w.admission.ID]
	return c.term == a.node.hard.Term && c.applied >= w.admission.reservationRevision && c.applied != 0
}

func (a *RaftActor) checkAdmissionRequest(r RaftRuntimeAdmitLearner) error {
	if r.ID == 0 || r.reservationRevision == 0 {
		return ErrInvalidRaftConfigurationRequest
	}
	if p := a.node.configuration; p != nil && (p.jointIndex != 0 || p.pendingAdmission != nil) {
		return ErrRaftConfigurationInProgress
	}
	if a.node.member(r.ID) || a.node.configuration.admission(r.ID) != nil {
		return ErrRaftConfigurationConflict // 已接纳或退休的编号不能重复追加接纳。
	}
	if !a.node.bootstrapReplica(r.ID) {
		return ErrRaftConfigurationUnsupported
	}
	record, exists := a.store.records[learnerReservationKey(r.ID)]
	if !exists || record.Revision != r.reservationRevision || a.applied < record.Revision {
		return ErrRaftConfigurationConflict
	}
	return nil
}

func (a *RaftActor) prepareLearnerAdmissionAdvance(operation *raftOperation) bool {
	w := a.configurationWait
	if w == nil || w.admission == nil || w.result.Index != 0 {
		return true
	}
	r := *w.admission
	err := a.checkAdmissionRequest(r)
	var data []byte
	if err == nil {
		data, err = a.learnerAdmissionData(r.ID)
	}
	if errors.Is(err, ErrRaftLearnerUnconfirmed) {
		return true
	}
	if err == nil {
		operation.proposal, err = a.node.prepareConfigurationEntry(RaftEntryLearnerAdmission, data)
	}
	if err != nil {
		a.endConfigurationWait(&operation.context, err)
		a.checkFailure()
		return true
	}
	decoded, _ := decodeLearnerAdmission(data)
	target := a.node.config
	if a.node.configuration != nil {
		target = a.node.configuration.stable
	}
	target.Version, target.Voters, target.Learners = decoded.change.Version, decoded.change.Voters, decoded.change.Learners
	w.target = raftConfigurationIdentity(target)
	w.result = RaftRuntimeConfigurationResult{Version: decoded.change.Version, Index: operation.proposal.index, Term: operation.proposal.hard.Term}
	return true
}

func (a *RaftActor) learnerAdmissionData(id uint64) ([]byte, error) {
	n := a.node
	if err := n.writable(); err != nil {
		return nil, err
	}
	if n.role != RaftLeader {
		return nil, ErrRaftNotLeader
	}
	current := n.config
	if n.configuration != nil {
		if n.configuration.jointIndex != 0 || n.configuration.pendingAdmission != nil {
			return nil, ErrRaftConfigurationInProgress
		}
		current = n.configuration.stable
	}
	if !n.bootstrapReplica(id) || n.member(id) {
		return nil, ErrRaftConfigurationUnsupported
	}
	record, exists := a.store.records[learnerReservationKey(id)]
	c := a.learnerConfirmations[id]
	peer := n.peers[id]
	if !exists || c.term != n.hard.Term || c.revision != record.Revision || c.applied < record.Revision || c.request == 0 || c.digest != sha256.Sum256(record.Value) || a.applied < record.Revision || peer == nil || peer.snapshot || peer.match < record.Revision {
		return nil, ErrRaftLearnerUnconfirmed
	}
	reservation, err := decodeLearnerReservation(record.Value)
	if err != nil {
		return nil, err
	}
	learners := append(slices.Clone(current.Learners), id)
	data, err := runtimeConfigurationChange(current, current.Voters, learners)
	if err != nil {
		return nil, err
	}
	change, err := decodeRaftConfigurationChange(data)
	if err != nil {
		return nil, err
	}
	r := raftLearnerAdmission{change: change, reservation: reservation, revision: record.Revision, term: n.hard.Term, request: c.request, applied: c.applied}
	if err := r.check(n.config, current); err != nil {
		return nil, err
	}
	return r.encode(), nil
}
