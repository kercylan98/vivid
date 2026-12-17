package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sort"
	"strings"
)

const (
	snapshotVersion  = 1
	maxSnapshotBytes = 256 << 20 // 覆盖最大保护额度、记录头与协调记录，不代表实际可用容量
	snapshotHeader   = "VIVIDCS1"
)

var ErrInvalidSnapshot = errors.New("invalid coordination snapshot")

// Snapshot 返回独立且顺序固定的检查点，包含应用位置；不写磁盘，也不保证断电恢复。
// 校验和只用于发现损坏，不提供认证。后续持久化层负责日志、刷盘和原子安装。
func (s *Store) Snapshot() []byte {
	keys := make([]string, 0, len(s.records))
	for key := range s.records {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	headerSize := len(snapshotHeader) + sha256.Size
	data := make([]byte, headerSize, headerSize+16+len(keys)*16+s.bytes)
	copy(data, snapshotHeader)
	data = binary.LittleEndian.AppendUint32(data, snapshotVersion)
	data = binary.LittleEndian.AppendUint64(data, s.index)
	data = binary.LittleEndian.AppendUint32(data, uint32(len(keys)))
	for _, key := range keys {
		record := s.records[key]
		data = binary.LittleEndian.AppendUint32(data, uint32(len(key)))
		data = binary.LittleEndian.AppendUint32(data, uint32(len(record.Value)))
		data = binary.LittleEndian.AppendUint64(data, record.Revision)
		data = append(data, key...)
		data = append(data, record.Value...)
	}
	version := uint32(snapshotVersion)
	if customStoragePolicy(s.limits) {
		version++
		data = append(data, encodeStoragePolicy(s.limits)...)
	}
	if s.manifest != [32]byte{} {
		version += 2
		data = append(data, s.manifest[:]...)
	}
	binary.LittleEndian.PutUint32(data[headerSize:], version)
	checksum := sha256.Sum256(data[headerSize:])
	copy(data[len(snapshotHeader):headerSize], checksum[:])
	return data
}

// Restore 校验后构造独立状态机，不覆盖正在运行的实例。
// 安装资格及其共识组身份由后续共识层核对，不能借此绕过已提交日志或回退隔离令牌。
func Restore(data []byte) (*Store, error) {
	headerSize := len(snapshotHeader) + sha256.Size
	if len(data) < headerSize+16 || len(data) > maxSnapshotBytes || string(data[:len(snapshotHeader)]) != snapshotHeader {
		return nil, ErrInvalidSnapshot
	}
	payload := data[headerSize:]
	checksum := sha256.Sum256(payload)
	if !bytes.Equal(data[len(snapshotHeader):headerSize], checksum[:]) {
		return nil, ErrInvalidSnapshot
	}
	version := binary.LittleEndian.Uint32(payload)
	index := binary.LittleEndian.Uint64(payload[4:])
	count := binary.LittleEndian.Uint32(payload[12:])
	payload = payload[16:]
	store := &Store{index: index}
	if version == snapshotVersion+2 || version == snapshotVersion+3 {
		if len(payload) < 32 {
			return nil, ErrInvalidSnapshot
		}
		copy(store.manifest[:], payload[len(payload)-32:])
		if store.manifest == [32]byte{} {
			return nil, ErrInvalidSnapshot
		}
		payload = payload[:len(payload)-32]
		version -= 2
	}
	if version == snapshotVersion+1 {
		if len(payload) < storagePolicyBytes {
			return nil, ErrInvalidSnapshot
		}
		var err error
		store.limits, err = decodeStoragePolicy(payload[len(payload)-storagePolicyBytes:])
		if err != nil || !customStoragePolicy(store.limits) {
			return nil, ErrInvalidSnapshot
		}
		payload = payload[:len(payload)-storagePolicyBytes]
	} else if version != snapshotVersion {
		return nil, ErrInvalidSnapshot
	}
	if uint64(count) > uint64(maxEntries+store.storagePolicy().Entries) || uint64(count)*16 > uint64(len(payload)) {
		return nil, ErrInvalidSnapshot
	}
	if count > 0 {
		store.records = make(map[string]Record, count)
	}
	for range count {
		if len(payload) < 16 {
			return nil, ErrInvalidSnapshot
		}
		keyBytes := uint64(binary.LittleEndian.Uint32(payload))
		valueBytes := uint64(binary.LittleEndian.Uint32(payload[4:]))
		revision := binary.LittleEndian.Uint64(payload[8:])
		payload = payload[16:]
		if keyBytes == 0 || keyBytes > maxKeyBytes || valueBytes > maxValueBytes || keyBytes+valueBytes > uint64(len(payload)) || revision == 0 || revision > index {
			return nil, ErrInvalidSnapshot
		}
		key := string(payload[:keyBytes])
		if !validKey(key) {
			return nil, ErrInvalidSnapshot
		}
		if strings.HasPrefix(key, businessPrefix) && !validBusinessKey(key) {
			return nil, ErrInvalidSnapshot
		}
		if key == memberRegistrationKey && !validMemberRegistration(payload[keyBytes:keyBytes+valueBytes]) {
			return nil, ErrInvalidSnapshot
		}
		if strings.HasPrefix(key, virtualStatePrefix) && (!validVirtualState(key, payload[keyBytes:keyBytes+valueBytes]) || binary.LittleEndian.Uint64(payload[keyBytes:keyBytes+8]) >= revision) {
			return nil, ErrInvalidSnapshot
		}
		if strings.HasPrefix(key, virtualStatePrefix) && valueBytes > uint64(virtualStateHeader+store.storagePolicy().ActorStateBytes) {
			return nil, ErrInvalidSnapshot
		}
		if strings.HasPrefix(key, virtualSessionPrefix) {
			session, err := decodeVirtualSession(payload[keyBytes : keyBytes+valueBytes])
			if err != nil || key != VirtualSessionKey(session.Owner.InstanceID) || session.OpenedAt >= revision {
				return nil, ErrInvalidSnapshot
			}
			if session.Fenced {
				store.fences = append(store.fences, key)
			}
		}
		if strings.HasPrefix(key, virtualOwnershipPrefix) {
			store.indexOwnership(key, nil, payload[keyBytes:keyBytes+valueBytes])
		}
		if _, exists := store.records[key]; exists {
			return nil, ErrInvalidSnapshot
		}
		if !store.hasCapacity(key, int(valueBytes)) {
			return nil, ErrInvalidSnapshot
		}
		cost := int(keyBytes + valueBytes)
		store.bytes += cost
		if strings.HasPrefix(key, businessPrefix) {
			store.businessBytes += cost
			store.businessEntries++
		}
		store.records[key] = Record{Value: bytes.Clone(payload[keyBytes : keyBytes+valueBytes]), Revision: revision}
		if strings.HasPrefix(key, learnerReservationPrefix) {
			store.reservations = append(store.reservations, key)
		}
		payload = payload[keyBytes+valueBytes:]
	}
	if len(payload) != 0 {
		return nil, ErrInvalidSnapshot
	}
	if err := store.checkMemberReplacement(); err != nil {
		return nil, err
	}
	if err := store.checkLearnerReservations(); err != nil {
		return nil, err
	}
	if err := store.restoreSessions(); err != nil {
		return nil, err
	}
	return store, nil
}
