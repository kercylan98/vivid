package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const virtualBackupMagic = "VIVIDVB1"

var ErrInvalidVirtualBackup = errors.New("invalid virtual actor backup")

// ExportVirtualBackup 独占打开本地副本，只导出持久化 Commit 已应用的业务数据。
// 不联络原组，副本可能落后；恢复时保留的未提交日志不进入备份。
func ExportVirtualBackup(path, source string, config RaftConfig) (err error) {
	storage, err := OpenRaftStorage(source, config)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, storage.Close()) }()
	node, err := NewRaftNode(storage)
	if err != nil {
		return err
	}
	store, err := replayRaftStore(node, new(Store), nil)
	if err != nil {
		return err
	}
	business := &Store{index: 1, records: make(map[string]Record)}
	for key, record := range store.records {
		if !strings.HasPrefix(key, virtualStatePrefix) {
			continue
		}
		if !validVirtualState(key, record.Value) {
			return ErrInvalidVirtualState
		}
		value := make([]byte, len(record.Value))
		copy(value[virtualStateHeader:], record.Value[virtualStateHeader:])
		business.records[key] = Record{Value: value, Revision: 1}
		business.bytes += len(key) + len(value)
	}
	data := append([]byte(virtualBackupMagic), make([]byte, sha256.Size)...)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(config.GroupID)))
	data = append(data, config.GroupID...)
	data = binary.LittleEndian.AppendUint64(data, store.Index())
	data = append(data, business.Snapshot()...)
	digest := sha256.Sum256(data[len(virtualBackupMagic)+sha256.Size:])
	copy(data[len(virtualBackupMagic):], digest[:])
	return publishVirtualBackup(path, data)
}

// RestoreVirtualBackup 只发布一个全新节点入口；不打开或覆盖已有 WAL。
// 所有初始节点须使用同一备份和相同的新组声明，之后以普通恢复方式启动。
func RestoreVirtualBackup(path, target string, config RaftConfig) (err error) {
	return restoreVirtualBackup(path, target, config, nil)
}

// stage 仅供固定发布边界的故障测试，普通入口不执行回调。
func restoreVirtualBackup(path, target string, config RaftConfig, stage func(string) error) (err error) {
	config, err = normalizeRaftConfig(config)
	if err != nil || config.Bootstrap != nil || config.Version != 1 {
		return errors.Join(ErrInvalidRaftConfig, err)
	}
	data, err := readVirtualBackup(path)
	if err != nil {
		return err
	}
	group, store, err := decodeVirtualBackup(data)
	if err != nil {
		return err
	}
	if group == config.GroupID {
		return ErrRaftIdentity
	}
	if len(config.Registration) != 0 {
		command, _ := RegisterMembersCommand(0, config.Registration)
		if store.bytes+len(command.Key)+len(command.Value) > maxStateBytes || len(store.records) >= maxEntries {
			return ErrCapacity
		}
		if store.records == nil {
			store.records = make(map[string]Record)
		}
		store.records[command.Key] = Record{Value: command.Value, Revision: 1}
		store.bytes += len(command.Key) + len(command.Value)
	}
	// 先锁定最终路径；完整快照和完整 WAL 就绪后，最后一次无覆盖发布才建立恢复入口。
	target, lock, err := lockRaftStorage(target)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if _, err := os.Lstat(target); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	snapshot := store.Snapshot()
	digest := sha256.Sum256(snapshot)
	storage := &RaftStorage{config: config, path: target}
	if err := storage.writeSnapshot(snapshot, digest); err != nil {
		return err
	}
	if stage != nil {
		if err := stage("snapshot"); err != nil {
			return err
		}
	}
	file, err := os.CreateTemp(filepath.Dir(target), ".vivid-restore-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	if err := file.Close(); err != nil {
		os.Remove(temporary)
		return err
	}
	if err := os.Remove(temporary); err != nil {
		return err
	}
	defer os.Remove(temporary)
	journal, err := CreateJournal(temporary)
	if err != nil {
		return err
	}
	if _, err = journal.Append(encodeRaftConfig(config)); err == nil {
		_, err = journal.Append(encodeRaftCheckpoint(1, 1, RaftHardState{Term: 1, Commit: 1}, digest, nil))
	}
	err = errors.Join(err, journal.Close())
	if err != nil {
		return err
	}
	if stage != nil {
		if err := stage("candidate"); err != nil {
			return err
		}
	}
	if err := publishJournal(temporary, target); err != nil {
		return err
	}
	if stage != nil {
		return stage("published")
	}
	return nil
}

func decodeVirtualBackup(data []byte) (string, *Store, error) {
	header := len(virtualBackupMagic) + sha256.Size
	if len(data) < header+2+8 || len(data) > maxSnapshotBytes+header+2+maxRaftGroupBytes+8 || string(data[:len(virtualBackupMagic)]) != virtualBackupMagic {
		return "", nil, ErrInvalidVirtualBackup
	}
	payload := data[header:]
	digest := sha256.Sum256(payload)
	if !bytes.Equal(data[len(virtualBackupMagic):header], digest[:]) {
		return "", nil, ErrInvalidVirtualBackup
	}
	size := int(binary.LittleEndian.Uint16(payload))
	if size == 0 || size > maxRaftGroupBytes || size+10 > len(payload) {
		return "", nil, ErrInvalidVirtualBackup
	}
	group := string(payload[2 : 2+size])
	if !utf8.ValidString(group) {
		return "", nil, ErrInvalidVirtualBackup
	}
	store, err := Restore(payload[2+size+8:])
	if err != nil || store.Index() != 1 {
		return "", nil, errors.Join(ErrInvalidVirtualBackup, err)
	}
	for key, record := range store.records {
		if !strings.HasPrefix(key, virtualStatePrefix) || record.Revision != 1 || [virtualStateHeader]byte(record.Value) != [virtualStateHeader]byte{} {
			return "", nil, ErrInvalidVirtualBackup
		}
	}
	return group, store, nil
}

func readVirtualBackup(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	limit := int64(maxSnapshotBytes + len(virtualBackupMagic) + sha256.Size + 2 + maxRaftGroupBytes + 8)
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > limit {
		return nil, errors.Join(ErrInvalidVirtualBackup, file.Close())
	}
	// 复用快照读取的有界分配，并保留额外封装额度。
	data := make([]byte, int(info.Size()))
	_, err = file.ReadAt(data, 0)
	return data, errors.Join(err, file.Close())
}

func publishVirtualBackup(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".vivid-backup-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	err = writeJournalAt(file, data, 0)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	return publishJournal(temporary, path)
}
