package clusterstore

import "encoding/binary"

// 接纳历史与配置同批保存，正文只保留不可替换绑定，不重复保存每次的完整角色表。
// 最多256项仍须完整落在快照首块，准入不恢复大业务负载。
func encodeAdmissionCheckpoint(p *raftConfigurationProgress) []byte {
	base := encodeBaseCheckpointConfiguration(p)
	data := append([]byte("VIVIDSC2"), make([]byte, 8)...)
	binary.LittleEndian.PutUint32(data[8:], uint32(len(base)))
	binary.LittleEndian.PutUint32(data[12:], uint32(len(p.admitted)))
	data = append(data, base...)
	for _, r := range p.admitted {
		body := r.reservation.encode()
		data = binary.LittleEndian.AppendUint32(data, uint32(48+len(body)))
		for _, value := range []uint64{r.index, r.change.Version, r.revision, r.term, r.request, r.applied} {
			data = binary.LittleEndian.AppendUint64(data, value)
		}
		data = append(data, body...)
	}
	return data
}

func decodeAdmissionCheckpoint(data []byte, initial RaftConfig, index uint64) (*raftConfigurationProgress, error) {
	if len(data) < 16 || len(data) > maxRaftCheckpointConfigurationBytes {
		return nil, ErrInvalidRaftState
	}
	size, count := uint64(binary.LittleEndian.Uint32(data[8:])), uint64(binary.LittleEndian.Uint32(data[12:]))
	if count == 0 || count > maxRaftMembers || size < raftCheckpointConfigurationBytes || size > uint64(len(data)-16) || count*(4+48+learnerReservationHeader) > uint64(len(data)-16)-size {
		return nil, ErrInvalidRaftState
	}
	base := data[16 : 16+size]
	if string(base[:8]) != raftCheckpointConfigurationMagic {
		return nil, ErrInvalidRaftState
	}
	p, err := decodeRaftCheckpointConfiguration(base, initial, index)
	if err != nil || p == nil {
		return nil, ErrInvalidRaftState
	}
	data = data[16+size:]
	var previousIndex, previousVersion uint64
	for range count {
		if len(data) < 4 {
			return nil, ErrInvalidRaftState
		}
		n := uint64(binary.LittleEndian.Uint32(data))
		data = data[4:]
		if n < 48+learnerReservationHeader || n > 48+learnerReservationHeader+maxMemberAddressBytes+maxMemberDataCenterBytes || n > uint64(len(data)) {
			return nil, ErrInvalidRaftState
		}
		r := raftLearnerAdmission{index: binary.LittleEndian.Uint64(data), revision: binary.LittleEndian.Uint64(data[16:]), term: binary.LittleEndian.Uint64(data[24:]), request: binary.LittleEndian.Uint64(data[32:]), applied: binary.LittleEndian.Uint64(data[40:])}
		r.change.Version = binary.LittleEndian.Uint64(data[8:])
		r.reservation, err = decodeLearnerReservation(data[48:n])
		if err != nil || r.index > index || r.index <= previousIndex || r.change.Version <= initial.Version || r.change.Version <= previousVersion || r.change.Version > p.stable.Version || r.revision <= r.reservation.RegistrationRevision || r.revision >= r.index || r.applied < r.revision || r.applied >= r.index || r.term == 0 || r.request == 0 || p.admission(r.reservation.ID) != nil {
			return nil, ErrInvalidRaftState
		}
		if err := checkLearnerReservationIdentity(initial, r.reservation.encode()); err != nil {
			return nil, err
		}
		previousIndex, previousVersion = r.index, r.change.Version
		p.admitted = append(p.admitted, r)
		data = data[n:]
	}
	if len(data) != 0 || !supportsRaftConfiguration(initial, p, p.stable.Voters, p.stable.Learners) || p.jointIndex != 0 && !supportsRaftConfiguration(initial, p, p.pending.Voters, p.pending.Learners) {
		return nil, ErrInvalidRaftState
	}
	return p, nil
}

func checkAdmissionSnapshot(config RaftConfig, store *Store, p *raftConfigurationProgress) error {
	if p == nil {
		return nil
	}
	if len(p.admitted) != 0 {
		if err := checkStoreRegistration(config, store); err != nil {
			return err
		}
	}
	for _, r := range p.admitted {
		if r.index > store.Index() {
			continue
		}
		if err := checkAdmissionBinding(config, store, r); err != nil {
			return err
		}
	}
	return nil
}
