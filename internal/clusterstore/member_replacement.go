package clusterstore

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/kercylan98/vivid"
)

const memberReplacementKey = "coordination:replacement"
const memberReplacementMagic = "VIVIDMR1"

// memberReplacement 绑定声明时的精确配置；只允许目标自己的首次接纳跨过一个版本。
// 其他配置变更令意图失效，不能在后续角色碰巧相同时重新执行旧意图。
type memberReplacement struct {
	oldID, learnerID, reservationRevision uint64
	base                                  RaftConfig
	cancelled                             bool
}

func (r memberReplacement) encode() []byte {
	data := append([]byte(nil), memberReplacementMagic...)
	if r.cancelled {
		return append(data, 1)
	}
	data = append(data, 0)
	for _, v := range []uint64{r.oldID, r.learnerID, r.reservationRevision, r.base.Version} {
		data = binary.LittleEndian.AppendUint64(data, v)
	}
	data = binary.LittleEndian.AppendUint16(data, uint16(len(r.base.Voters)))
	data = binary.LittleEndian.AppendUint16(data, uint16(len(r.base.Learners)))
	for _, ids := range [][]uint64{r.base.Voters, r.base.Learners} {
		for _, id := range ids {
			data = binary.LittleEndian.AppendUint64(data, id)
		}
	}
	return data
}

func decodeMemberReplacement(data []byte) (memberReplacement, error) {
	if len(data) < 9 || string(data[:8]) != memberReplacementMagic {
		return memberReplacement{}, ErrInvalidCommand
	}
	if data[8] == 1 && len(data) == 9 {
		return memberReplacement{cancelled: true}, nil
	}
	if data[8] != 0 || len(data) < 45 {
		return memberReplacement{}, ErrInvalidCommand
	}
	voters, learners := int(binary.LittleEndian.Uint16(data[41:])), int(binary.LittleEndian.Uint16(data[43:]))
	if !validRaftMemberCount(voters, learners) || len(data) != 45+(voters+learners)*8 {
		return memberReplacement{}, ErrInvalidCommand
	}
	r := memberReplacement{oldID: binary.LittleEndian.Uint64(data[9:]), learnerID: binary.LittleEndian.Uint64(data[17:]), reservationRevision: binary.LittleEndian.Uint64(data[25:])}
	r.base.Version = binary.LittleEndian.Uint64(data[33:])
	for i := 0; i < voters+learners; i++ {
		id := binary.LittleEndian.Uint64(data[45+i*8:])
		if i < voters {
			r.base.Voters = append(r.base.Voters, id)
		} else {
			r.base.Learners = append(r.base.Learners, id)
		}
	}
	if r.oldID == 0 || r.learnerID == 0 || r.oldID == r.learnerID || r.reservationRevision == 0 || r.base.Version == 0 || r.base.Version > ^uint64(0)-2 || !r.base.member(r.oldID) || r.base.voter(r.learnerID) {
		return memberReplacement{}, ErrInvalidCommand
	}
	v, l, err := normalizeRaftMembers(r.base.Voters, r.base.Learners)
	if err != nil || !slices.Equal(v, r.base.Voters) || !slices.Equal(l, r.base.Learners) {
		return memberReplacement{}, ErrInvalidCommand
	}
	return r, nil
}

func (r memberReplacement) ready() RaftConfig {
	c := r.base
	if !c.member(r.learnerID) {
		c.Version++
		c.Learners = append(slices.Clone(c.Learners), r.learnerID)
		slices.Sort(c.Learners)
	}
	return c
}

func (r memberReplacement) target() RaftConfig {
	c := r.ready()
	c.Version++
	c.Voters, c.Learners = slices.Clone(c.Voters), slices.Clone(c.Learners)
	if i := slices.Index(c.Voters, r.oldID); i >= 0 {
		c.Voters[i] = r.learnerID
		slices.Sort(c.Voters)
	}
	c.Learners = slices.DeleteFunc(c.Learners, func(id uint64) bool { return id == r.oldID || r.base.voter(r.oldID) && id == r.learnerID })
	return c
}

func (s *Store) replacement() (memberReplacement, uint64, error) {
	record, ok := s.records[memberReplacementKey]
	if !ok {
		return memberReplacement{}, 0, nil
	}
	r, err := decodeMemberReplacement(record.Value)
	return r, record.Revision, err
}

func (s *Store) checkMemberReplacement() error {
	r, revision, err := s.replacement()
	if err != nil {
		return ErrInvalidSnapshot
	}
	if revision == 0 || r.cancelled {
		return nil
	}
	reservation, binding, err := s.LearnerReservation(r.learnerID)
	members, _, regErr := s.RegisteredMembers()
	if err != nil || regErr != nil || binding != r.reservationRevision || binding >= revision || !reservation.registered(members) {
		return ErrInvalidSnapshot
	}
	for _, id := range raftMembers(r.base) {
		if !slices.ContainsFunc(members, func(m RegisteredMember) bool { return m.ID == id }) {
			return ErrInvalidSnapshot
		}
	}
	return nil
}

func (s *Store) applyMemberReplacement(command Command) Result {
	current, exists := s.records[memberReplacementKey]
	result := Result{Revision: current.Revision}
	if current.Revision != command.ExpectedRevision {
		return result
	}
	r, _ := decodeMemberReplacement(command.Value)
	if !r.cancelled {
		_, revision, err := s.LearnerReservation(r.learnerID)
		if err != nil || revision != r.reservationRevision || revision >= s.index {
			return result
		}
		members, _, err := s.RegisteredMembers()
		if err != nil {
			return result
		}
		for _, id := range raftMembers(r.base) {
			if !slices.ContainsFunc(members, func(m RegisteredMember) bool { return m.ID == id }) {
				return result
			}
		}
	}
	cost := s.bytes + len(command.Value) - len(current.Value)
	if !exists {
		cost += len(memberReplacementKey)
	}
	if cost > maxStateBytes || !exists && len(s.records) >= maxEntries {
		result.Err = ErrCapacity
		return result
	}
	if s.records == nil {
		s.records = make(map[string]Record)
	}
	s.records[memberReplacementKey] = Record{Value: bytes.Clone(command.Value), Revision: s.index}
	s.bytes = cost
	return Result{Applied: true, Revision: s.index}
}

func (a *RaftActor) replacementStatus() *vivid.CoordinationMemberReplacementStatus {
	r, revision, err := a.store.replacement()
	if err != nil || revision == 0 {
		return nil
	}
	status := &vivid.CoordinationMemberReplacementStatus{OldID: r.oldID, LearnerID: r.learnerID, Revision: revision, Phase: vivid.CoordinationReplacementStale}
	if r.cancelled {
		status.Phase = vivid.CoordinationReplacementCancelled
		return status
	}
	current := a.node.config
	p := a.node.configuration
	if p != nil {
		current = p.stable
	}
	same := func(c RaftConfig) bool { return raftConfigurationIdentity(c) == raftConfigurationIdentity(current) }
	switch {
	case same(r.target()):
		status.Phase = vivid.CoordinationReplacementCompleted
	case p != nil && p.jointIndex != 0:
		if same(r.ready()) && p.pending.Version == r.target().Version && slices.Equal(p.pending.Voters, r.target().Voters) && slices.Equal(p.pending.Learners, r.target().Learners) {
			status.Phase = vivid.CoordinationReplacementChanging
		}
	case same(r.ready()):
		status.Phase = vivid.CoordinationReplacementWaitingCatchup
	case same(r.base):
		status.Phase = vivid.CoordinationReplacementWaitingAdmission
	}
	return status
}
