package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
	"strings"
)

const (
	learnerReservationPrefix = "coordination:learner:"
	learnerReservationMagic  = "VIVIDLR2"
	learnerReservationHeader = 8 + sha256.Size + 8 + 8 + sha256.Size + 4
)

var ErrLearnerReservationConflict = errors.New("learner reservation conflicts with registration or existing binding")

// LearnerReservation 固定一次待接纳目标与原组、登记依据，不授予成员或投票资格。
// 记录不表示目标已应用该依据、追平日志或可晋升，接纳协议须另行核对。
type LearnerReservation struct {
	Group                [sha256.Size]byte
	ID                   uint64
	RegistrationRevision uint64
	RegistrationDigest   [sha256.Size]byte
	Address              string
	DataCenter           string
}

func learnerReservationKey(id uint64) string {
	return learnerReservationPrefix + strconv.FormatUint(id, 10)
}

// PrepareLearnerReservation 从已应用登记准备不可替换的接纳预留，重放时仍会核对当前依据。
// 来源须可信；本地准备不证明多数派提交，不创建WAL或改变运行时角色。
func (s *Store) PrepareLearnerReservation(initial RaftConfig, id uint64) (Command, error) {
	config, err := s.PrepareRaftBootstrap(initial, id)
	if err != nil {
		return Command{}, err
	}
	reservation := LearnerReservation{Group: raftGroupToken(config), ID: id, Address: config.Bootstrap.Address, DataCenter: config.Bootstrap.DataCenter,
		RegistrationRevision: config.Bootstrap.Revision, RegistrationDigest: config.Bootstrap.Digest}
	return Command{Operation: ReserveLearner, Key: learnerReservationKey(id), ExpectedRevision: reservation.RegistrationRevision, Value: reservation.encode()}, nil
}

// LearnerReservation 返回独立的本地预留和首次写入位置，不提供线性一致或接纳授权。
func (s *Store) LearnerReservation(id uint64) (LearnerReservation, uint64, error) {
	record, exists := s.records[learnerReservationKey(id)]
	if !exists {
		return LearnerReservation{}, 0, nil
	}
	reservation, err := decodeLearnerReservation(record.Value)
	return reservation, record.Revision, err
}

func (r LearnerReservation) encode() []byte {
	data := make([]byte, 0, learnerReservationHeader+len(r.Address)+len(r.DataCenter))
	data = append(data, learnerReservationMagic...)
	data = append(data, r.Group[:]...)
	data = binary.LittleEndian.AppendUint64(data, r.ID)
	data = binary.LittleEndian.AppendUint64(data, r.RegistrationRevision)
	data = append(data, r.RegistrationDigest[:]...)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(r.Address)))
	data = binary.LittleEndian.AppendUint16(data, uint16(len(r.DataCenter)))
	data = append(data, r.Address...)
	return append(data, r.DataCenter...)
}

// decodeLearnerReservation 先核对长度与规范格式，返回值不借用输入。
func decodeLearnerReservation(data []byte) (LearnerReservation, error) {
	if len(data) < learnerReservationHeader || len(data) > learnerReservationHeader+maxMemberAddressBytes+maxMemberDataCenterBytes || string(data[:8]) != learnerReservationMagic {
		return LearnerReservation{}, ErrInvalidCommand
	}
	size := int(binary.LittleEndian.Uint16(data[88:]))
	dcBytes := int(binary.LittleEndian.Uint16(data[90:]))
	if size == 0 || size > maxMemberAddressBytes || dcBytes > maxMemberDataCenterBytes || len(data) != learnerReservationHeader+size+dcBytes {
		return LearnerReservation{}, ErrInvalidCommand
	}
	r := LearnerReservation{ID: binary.LittleEndian.Uint64(data[40:]), RegistrationRevision: binary.LittleEndian.Uint64(data[48:]), Address: string(data[learnerReservationHeader : learnerReservationHeader+size]), DataCenter: string(data[learnerReservationHeader+size:])}
	copy(r.Group[:], data[8:40])
	copy(r.RegistrationDigest[:], data[56:88])
	if r.ID == 0 || r.RegistrationRevision == 0 || r.Group == [sha256.Size]byte{} || r.RegistrationDigest == [sha256.Size]byte{} || !validMemberAddress(r.Address) || !validMemberDataCenter(r.DataCenter) {
		return LearnerReservation{}, ErrInvalidCommand
	}
	return r, nil
}

func reservedCoordinationKey(key string) bool {
	return key == memberReplacementKey || key == memberRegistrationKey || strings.HasPrefix(key, learnerReservationPrefix) || strings.HasPrefix(key, virtualSessionPrefix) || strings.HasPrefix(key, virtualStatePrefix) || strings.HasPrefix(key, businessPrefix)
}

// checkRegistration 在首次应用时要求原登记版本、摘要及目标完全匹配。
// 摘要和地址均不提供远端身份认证；完整恢复另行允许后续追加登记。
func (r LearnerReservation) checkRegistration(store *Store) error {
	record, exists := store.records[memberRegistrationKey]
	if !exists || record.Revision != r.RegistrationRevision {
		return ErrLearnerReservationConflict
	}
	if sha256.Sum256(record.Value) != r.RegistrationDigest {
		return ErrLearnerReservationConflict
	}
	members, err := decodeRegisteredMembers(record.Value)
	if err != nil {
		return err
	}
	if r.registered(members) {
		return nil
	}
	return ErrLearnerReservationConflict
}

func (r LearnerReservation) registered(members []RegisteredMember) bool {
	index, exists := slices.BinarySearchFunc(members, r.ID, func(member RegisteredMember, id uint64) int {
		if member.ID < id {
			return -1
		}
		if member.ID > id {
			return 1
		}
		return 0
	})
	return exists && members[index].Address == r.Address && members[index].DataCenter == r.DataCenter
}

// applyLearnerReservation 只预留一次；重复或冲突均消费位置，绝不替换原绑定或复用版本。
func (s *Store) applyLearnerReservation(command Command) Result {
	current, exists := s.records[command.Key]
	result := Result{Revision: current.Revision}
	if exists {
		if !bytes.Equal(current.Value, command.Value) {
			result.Err = ErrLearnerReservationConflict
		}
		return result
	}
	reservation, _ := decodeLearnerReservation(command.Value) // Apply 已完成格式校验。
	if len(s.reservations) != 0 {
		first, err := decodeLearnerReservation(s.records[s.reservations[0]].Value)
		if err != nil || first.Group != reservation.Group {
			result.Err = ErrLearnerReservationConflict
			return result
		}
	}
	if err := reservation.checkRegistration(s); err != nil {
		result.Err = ErrLearnerReservationConflict
		return result
	}
	newBytes := s.bytes + len(command.Key) + len(command.Value)
	if !s.hasCapacity(command.Key, len(command.Value)) {
		result.Err = ErrCapacity
		return result
	}
	// 有效依据必然来自已有登记，因此records非nil；独立副本与普通写入相同。
	s.records[command.Key] = Record{Value: bytes.Clone(command.Value), Revision: s.index}
	s.bytes = newBytes
	s.reservations = append(s.reservations, command.Key)
	return Result{Applied: true, Revision: s.index}
}

// checkLearnerReservations 只在完整恢复后核对跨记录约束，不在普通命令热路径扫描预留。
func (s *Store) checkLearnerReservations() error {
	if len(s.reservations) == 0 {
		return nil
	}
	registration, exists := s.records[memberRegistrationKey]
	members, err := decodeRegisteredMembers(registration.Value)
	if !exists || err != nil {
		return ErrInvalidSnapshot
	}
	digest := sha256.Sum256(registration.Value)
	var group [sha256.Size]byte
	count := 0
	for _, key := range s.reservations {
		record := s.records[key]
		reservation, err := decodeLearnerReservation(record.Value)
		count++
		if err != nil || count > maxRaftMembers || key != learnerReservationKey(reservation.ID) || record.Revision <= reservation.RegistrationRevision {
			return ErrInvalidSnapshot
		}
		if group != [sha256.Size]byte{} && group != reservation.Group {
			return ErrInvalidSnapshot
		}
		group = reservation.Group
		if registration.Revision < reservation.RegistrationRevision || registration.Revision == reservation.RegistrationRevision && digest != reservation.RegistrationDigest || !reservation.registered(members) {
			return ErrInvalidSnapshot
		}
	}
	return nil
}

func checkLearnerReservationIdentity(config RaftConfig, data []byte) error {
	reservation, err := decodeLearnerReservation(data)
	if err != nil {
		return err
	}
	if len(config.Registration) == 0 || reservation.Group != raftGroupToken(config) || config.member(reservation.ID) {
		return ErrRaftIdentity
	}
	return nil
}
