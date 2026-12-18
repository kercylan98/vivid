package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
)

const (
	raftRecordMagic            = "VIVIDRF3"
	raftConfigRecord           = 5
	raftRegisteredConfigRecord = 6
	raftBootstrapConfigRecord  = 7
	raftStoragePolicyOffset    = 3 // 8–10 为带不可变容量策略的三种配置记录
	raftManifestOffset         = 6 // 11–16 为绑定分片目录的普通及容量策略记录
	raftUpdateRecord           = 2
	raftConfigHeaderBytes      = 31
	raftUpdateHeaderBytes      = 37
	raftEntryHeaderBytes       = 21
)

func encodeRaftConfig(config RaftConfig) []byte {
	data := make([]byte, 0, raftConfigHeaderBytes+len(config.GroupID)+(len(config.Voters)+len(config.Learners))*8)
	data = append(data, raftRecordMagic...)
	data = append(data, raftConfigRecord)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(config.GroupID)))
	data = binary.LittleEndian.AppendUint64(data, config.NodeID)
	data = binary.LittleEndian.AppendUint64(data, config.Version)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(config.Voters)))
	data = binary.LittleEndian.AppendUint16(data, uint16(len(config.Learners)))
	data = append(data, config.GroupID...)
	for _, id := range config.Voters {
		data = binary.LittleEndian.AppendUint64(data, id)
	}
	for _, id := range config.Learners {
		data = binary.LittleEndian.AppendUint64(data, id)
	}
	if len(config.Registration) != 0 {
		data[8] = raftRegisteredConfigRecord
		command, _ := RegisterMembersCommand(0, config.Registration)
		data = append(data, command.Value...)
	}
	if config.Bootstrap != nil {
		data[8] = raftBootstrapConfigRecord
		data = binary.LittleEndian.AppendUint64(data, config.Bootstrap.Revision)
		data = append(data, config.Bootstrap.Digest[:]...)
		data = append(data, config.Bootstrap.Address...)
		data = append(data, config.Bootstrap.DataCenter...)
		data = binary.LittleEndian.AppendUint16(data, uint16(len(config.Bootstrap.Address)))
		data = binary.LittleEndian.AppendUint16(data, uint16(len(config.Bootstrap.DataCenter)))
	}
	if customStoragePolicy(config.Storage) {
		data[8] += raftStoragePolicyOffset
		data = append(data, encodeStoragePolicy(config.Storage)...)
	}
	if config.Manifest != [32]byte{} {
		data[8] += raftManifestOffset
		data = append(data, config.Manifest[:]...)
	}
	return data
}

func validRaftConfigRecord(data []byte) bool {
	original := data
	var manifest [32]byte
	if len(data) > 8 && data[8] >= raftConfigRecord+raftManifestOffset && data[8] <= raftBootstrapConfigRecord+raftStoragePolicyOffset+raftManifestOffset {
		if len(data) < raftConfigHeaderBytes+32 {
			return false
		}
		copy(manifest[:], data[len(data)-32:])
		if manifest == [32]byte{} {
			return false
		}
		data = bytes.Clone(data[:len(data)-32])
		data[8] -= raftManifestOffset
	}
	var policy = (RaftConfig{}).Storage
	if len(data) > 8 && data[8] >= raftConfigRecord+raftStoragePolicyOffset && data[8] <= raftBootstrapConfigRecord+raftStoragePolicyOffset {
		if len(data) < raftConfigHeaderBytes+storagePolicyBytes {
			return false
		}
		var err error
		policy, err = decodeStoragePolicy(data[len(data)-storagePolicyBytes:])
		if err != nil || !customStoragePolicy(policy) {
			return false
		}
		data = bytes.Clone(data[:len(data)-storagePolicyBytes])
		data[8] -= raftStoragePolicyOffset
	}
	if len(data) < raftConfigHeaderBytes || string(data[:8]) != raftRecordMagic || data[8] != raftConfigRecord && data[8] != raftRegisteredConfigRecord && data[8] != raftBootstrapConfigRecord {
		return false
	}
	groupBytes := int(binary.LittleEndian.Uint16(data[9:]))
	count := int(binary.LittleEndian.Uint16(data[27:]))
	learners := int(binary.LittleEndian.Uint16(data[29:]))
	end := raftConfigHeaderBytes + groupBytes + (count+learners)*8
	if groupBytes > maxRaftGroupBytes || count+learners > maxRaftMembers || len(data) < end || data[8] == raftConfigRecord && len(data) != end {
		return false
	}
	config := RaftConfig{GroupID: string(data[raftConfigHeaderBytes : raftConfigHeaderBytes+groupBytes]), NodeID: binary.LittleEndian.Uint64(data[11:]), Version: binary.LittleEndian.Uint64(data[19:]), Voters: make([]uint64, count), Learners: make([]uint64, learners)}
	config.Storage = policy
	config.Manifest = manifest
	for i := range config.Voters {
		config.Voters[i] = binary.LittleEndian.Uint64(data[raftConfigHeaderBytes+groupBytes+i*8:])
	}
	for i := range config.Learners {
		config.Learners[i] = binary.LittleEndian.Uint64(data[raftConfigHeaderBytes+groupBytes+(count+i)*8:])
	}
	registrationEnd := len(data)
	if data[8] == raftBootstrapConfigRecord {
		if len(data)-end < 8+sha256.Size+5 {
			return false
		}
		size := int(binary.LittleEndian.Uint16(data[len(data)-4:]))
		dcBytes := int(binary.LittleEndian.Uint16(data[len(data)-2:]))
		registrationEnd = len(data) - 4 - size - dcBytes - 8 - sha256.Size
		if size == 0 || size > maxMemberAddressBytes || dcBytes > maxMemberDataCenterBytes || registrationEnd < end {
			return false
		}
		body := registrationEnd + 8 + sha256.Size
		config.Bootstrap = &RaftBootstrap{Revision: binary.LittleEndian.Uint64(data[registrationEnd:]), Address: string(data[body : body+size]), DataCenter: string(data[body+size : len(data)-4])}
		copy(config.Bootstrap.Digest[:], data[registrationEnd+8:registrationEnd+8+sha256.Size])
	}
	if data[8] == raftRegisteredConfigRecord || data[8] == raftBootstrapConfigRecord {
		var err error
		config.Registration, err = decodeRegisteredMembers(data[end:registrationEnd])
		if err != nil {
			return false
		}
	}
	canonical, err := normalizeRaftConfig(config)
	return err == nil && bytes.Equal(original, encodeRaftConfig(canonical))
}

func encodeRaftUpdate(update RaftUpdate) []byte {
	size := raftUpdateHeaderBytes + len(update.Entries)*raftEntryHeaderBytes
	for _, entry := range update.Entries {
		size += len(entry.Data)
	}
	data := make([]byte, 0, size)
	data = append(data, raftRecordMagic...)
	data = append(data, raftUpdateRecord)
	data = binary.LittleEndian.AppendUint64(data, update.HardState.Term)
	data = binary.LittleEndian.AppendUint64(data, update.HardState.Vote)
	data = binary.LittleEndian.AppendUint64(data, update.HardState.Commit)
	data = binary.LittleEndian.AppendUint32(data, uint32(len(update.Entries)))
	for _, entry := range update.Entries {
		data = binary.LittleEndian.AppendUint64(data, entry.Index)
		data = binary.LittleEndian.AppendUint64(data, entry.Term)
		data = binary.LittleEndian.AppendUint32(data, uint32(len(entry.Data)))
		data = append(data, byte(entry.Type))
		data = append(data, entry.Data...)
	}
	return data
}

// decodeRaftUpdate 只解析有界结构，状态转换约束统一由 prepare 校验。
// 负载暂借用本次 WAL 回调的输入，prepare 在状态保留前复制。
func decodeRaftUpdate(data []byte) (RaftUpdate, error) {
	if len(data) < raftUpdateHeaderBytes || len(data) > maxJournalRecordBytes || string(data[:8]) != raftRecordMagic || data[8] != raftUpdateRecord {
		return RaftUpdate{}, ErrInvalidRaftState
	}
	update := RaftUpdate{HardState: RaftHardState{Term: binary.LittleEndian.Uint64(data[9:]), Vote: binary.LittleEndian.Uint64(data[17:]), Commit: binary.LittleEndian.Uint64(data[25:])}}
	count := binary.LittleEndian.Uint32(data[33:])
	data = data[raftUpdateHeaderBytes:]
	if count > maxRaftEntries || uint64(count)*raftEntryHeaderBytes > uint64(len(data)) {
		return RaftUpdate{}, ErrInvalidRaftState
	}
	update.Entries = make([]RaftEntry, 0, count)
	for range count {
		if len(data) < raftEntryHeaderBytes {
			return RaftUpdate{}, ErrInvalidRaftState
		}
		index := binary.LittleEndian.Uint64(data)
		term := binary.LittleEndian.Uint64(data[8:])
		length := uint64(binary.LittleEndian.Uint32(data[16:]))
		kind := RaftEntryType(data[20])
		data = data[raftEntryHeaderBytes:]
		if length > maxRaftEntryBytes || length > uint64(len(data)) {
			return RaftUpdate{}, ErrInvalidRaftState
		}
		entry := RaftEntry{Index: index, Term: term, Data: data[:length:length], Type: kind}
		if !validRaftEntry(entry) {
			return RaftUpdate{}, ErrInvalidRaftState
		}
		update.Entries = append(update.Entries, entry)
		data = data[length:]
	}
	if len(data) != 0 {
		return RaftUpdate{}, ErrInvalidRaftState
	}
	return update, nil
}
