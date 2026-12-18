package clusterstore

import (
	"bytes"
	"encoding/binary"
)

const (
	raftCheckpointConfigurationMagic        = "VIVIDSC1"
	raftCheckpointConfigurationBytes        = 64
	maxRaftBaseCheckpointConfigurationBytes = raftCheckpointConfigurationBytes + maxRaftMembers*8 + raftConfigurationChangeBytes + maxRaftMembers*8
	maxRaftCheckpointConfigurationBytes     = maxRaftBaseCheckpointConfigurationBytes + 16 + maxRaftMembers*(4+48+learnerReservationHeader+maxMemberAddressBytes+maxMemberDataCenterBytes)
)

// configurationAt 只重放快照位置以内的配置，不复制业务负载，不使用其后的提交或在途进度。
// 只在压缩时扫描；普通固定配置直接返回，已发布的基准配置保持不可变。
func (s *RaftStorage) configurationAt(index uint64) (*raftConfigurationProgress, error) {
	if index < s.state.baseIndex || index > s.state.hard.Commit {
		return nil, ErrInvalidRaftUpdate
	}
	base := s.state.baseConfiguration
	if s.state.configuration == nil {
		return base, nil
	}
	progress := raftConfigurationProgress{stable: s.config}
	if base != nil {
		progress = *base
	}
	modified := false
	for _, entry := range s.state.entries[:index-s.state.baseIndex] {
		if entry.Type == RaftEntryNormal {
			continue
		}
		if err := progress.accept(entry, index, s.config); err != nil {
			return nil, err
		}
		modified = true
	}
	if !modified {
		return base, nil
	}
	return &progress, nil
}

// encodeRaftCheckpointConfiguration 不保存本地 NodeID；被移除节点仍须恢复后续配置。
// 快照只包含已提交前缀，完成条目若在其中已经归并到稳定配置，不保存未提交的完成位置。
func encodeRaftCheckpointConfiguration(progress *raftConfigurationProgress) []byte {
	if progress != nil && len(progress.admitted) != 0 {
		return encodeAdmissionCheckpoint(progress)
	}
	return encodeBaseCheckpointConfiguration(progress)
}

func encodeBaseCheckpointConfiguration(progress *raftConfigurationProgress) []byte {
	if progress == nil {
		return nil
	}
	config := progress.stable
	data := make([]byte, raftCheckpointConfigurationBytes, raftCheckpointConfigurationBytes+(len(config.Voters)+len(config.Learners))*8)
	copy(data, raftCheckpointConfigurationMagic)
	group := raftGroupIdentity(config)
	copy(data[8:40], group[:])
	binary.LittleEndian.PutUint64(data[40:], config.Version)
	binary.LittleEndian.PutUint16(data[48:], uint16(len(config.Voters)))
	binary.LittleEndian.PutUint16(data[50:], uint16(len(config.Learners)))
	binary.LittleEndian.PutUint64(data[52:], progress.jointIndex)
	for _, members := range [][]uint64{config.Voters, config.Learners} {
		for _, id := range members {
			data = binary.LittleEndian.AppendUint64(data, id)
		}
	}
	if progress.jointIndex != 0 {
		// 复用 CF1 的规范编码，稳定配置中的 NodeID 不参与目标记录的身份。
		record := progress.pending.encode()
		binary.LittleEndian.PutUint32(data[60:], uint32(len(record)))
		data = append(data, record...)
	}
	return data
}

func decodeRaftCheckpointConfiguration(data []byte, initial RaftConfig, index uint64) (*raftConfigurationProgress, error) {
	if len(data) >= 8 && string(data[:8]) == "VIVIDSC2" {
		return decodeAdmissionCheckpoint(data, initial, index)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if index == 0 || len(data) < raftCheckpointConfigurationBytes || len(data) > maxRaftCheckpointConfigurationBytes || string(data[:8]) != raftCheckpointConfigurationMagic {
		return nil, ErrInvalidRaftState
	}
	group := raftGroupIdentity(initial)
	if !bytes.Equal(data[8:40], group[:]) {
		return nil, ErrRaftIdentity
	}
	voters, learners := int(binary.LittleEndian.Uint16(data[48:])), int(binary.LittleEndian.Uint16(data[50:]))
	recordBytes := uint64(binary.LittleEndian.Uint32(data[60:]))
	if !validRaftMemberCount(voters, learners) || uint64(len(data)) != uint64(raftCheckpointConfigurationBytes+(voters+learners)*8)+recordBytes {
		return nil, ErrInvalidRaftState
	}
	config := initial
	config.Version = binary.LittleEndian.Uint64(data[40:])
	if config.Version < initial.Version {
		return nil, ErrRaftConfigurationConflict
	}
	members := make([]uint64, voters+learners)
	for i := range members {
		members[i] = binary.LittleEndian.Uint64(data[raftCheckpointConfigurationBytes+i*8:])
	}
	config.Voters, config.Learners = members[:voters:voters], members[voters:]
	if !validRaftMembers(config.Voters, config.Learners) {
		return nil, ErrInvalidRaftState
	}
	if config.Version == initial.Version && raftConfigurationIdentity(config) != raftConfigurationIdentity(initial) {
		return nil, ErrRaftConfigurationConflict
	}
	progress := &raftConfigurationProgress{stable: config, jointIndex: binary.LittleEndian.Uint64(data[52:])}
	if progress.jointIndex == 0 {
		if recordBytes != 0 || config.Version == initial.Version {
			return nil, ErrInvalidRaftState
		}
		return progress, nil
	}
	if progress.jointIndex > index || recordBytes == 0 {
		return nil, ErrInvalidRaftState
	}
	pending, err := decodeRaftConfigurationChange(data[len(data)-int(recordBytes):])
	if err != nil {
		return nil, err
	}
	if err := pending.checkConfiguration(config); err != nil {
		return nil, err
	}
	progress.pending = pending
	return progress, nil
}
