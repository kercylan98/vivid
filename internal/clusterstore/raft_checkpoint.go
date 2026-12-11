package clusterstore

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	raftCheckpointRecord = 3
	raftCheckpointBytes  = 8 + 1 + 8*5 + sha256.Size + 4
)

// RaftSnapshot 保存已应用状态和相应日志任期，不携带多数派授权。
// Data 为业务快照或包含配置的完整封装，业务恢复前须经 splitRaftSnapshot 取出内容。
type RaftSnapshot struct {
	Index uint64
	Term  uint64
	Data  []byte
}

// RaftSnapshotMetadata 在加载完整快照前提供传输大小，供分块传输预留额度。
// Digest 来自已经发布的恢复入口，不代替读取时的完整校验。
// Size 与 Digest 覆盖配置封装及业务内容；固定配置沿用业务文件摘要。
type RaftSnapshotMetadata struct {
	Index, Term, Size uint64
	Digest            [sha256.Size]byte
}

func (s *RaftStorage) SnapshotMetadata() (RaftSnapshotMetadata, error) {
	if err := s.available(); err != nil {
		return RaftSnapshotMetadata{}, err
	}
	if s.state.baseIndex == 0 {
		return RaftSnapshotMetadata{}, nil
	}
	info, err := os.Stat(s.snapshotPath(s.snapshot))
	if err != nil {
		return RaftSnapshotMetadata{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxSnapshotBytes {
		return RaftSnapshotMetadata{}, ErrInvalidSnapshot
	}
	prefix := raftSnapshotPrefix(s.state.baseIndex, s.state.baseTerm, encodeRaftCheckpointConfiguration(s.state.baseConfiguration))
	return RaftSnapshotMetadata{Index: s.state.baseIndex, Term: s.state.baseTerm, Size: uint64(info.Size() + int64(len(prefix))), Digest: raftSnapshotDigest(prefix, s.snapshot)}, nil
}

// Snapshot 返回最近成功安装的快照，尚无快照时返回零值。
// 数据独立于磁盘及后续调用，调用方恢复它后仍需应用到 Commit 的保留日志。
// 配置与业务负载共用一份有界缓冲，不返回遗漏配置的业务文件。
func (s *RaftStorage) Snapshot() (RaftSnapshot, error) {
	if err := s.available(); err != nil {
		return RaftSnapshot{}, err
	}
	if s.state.baseIndex == 0 {
		return RaftSnapshot{}, nil
	}
	prefix := raftSnapshotPrefix(s.state.baseIndex, s.state.baseTerm, encodeRaftCheckpointConfiguration(s.state.baseConfiguration))
	data, err := s.readSnapshotPrefix(s.snapshot, s.state.baseIndex, prefix)
	if err != nil {
		return RaftSnapshot{}, err
	}
	return RaftSnapshot{Index: s.state.baseIndex, Term: s.state.baseTerm, Data: data}, nil
}

// Compact 安装本地已应用的 Store 快照并回收此前的日志批次。
// 快照位置必须向前且不超过 Commit，内容须由调用方从对应位置的状态机生成。
// 不用于接收远端快照，不替代共识资格检查；调用期间输入不可修改。
// 切换入口的 I/O 错误要求关闭并恢复。安装后清理残留失败会返回错误，但新状态仍可用。
func (s *RaftStorage) Compact(data []byte) error {
	return s.compact(data, nil)
}

// compact 的阶段通知仅用于固定崩溃窗口测试，不进入普通写入路径。
func (s *RaftStorage) compact(data []byte, stage func(string) error) error {
	if err := s.writable(); err != nil {
		return err
	}
	store, err := Restore(data)
	if err != nil {
		return err
	}
	if err := checkStoreRegistration(s.config, store); err != nil {
		return err
	}
	index := store.Index()
	if index <= s.state.baseIndex || index > s.state.hard.Commit {
		return ErrInvalidRaftUpdate
	}
	configuration, err := s.configurationAt(index)
	if err != nil {
		return err
	}
	if err := checkAdmissionSnapshot(s.config, store, configuration); err != nil {
		return err
	}
	term, err := s.Term(index)
	if err != nil {
		return err
	}
	return s.rewriteSnapshot(RaftSnapshot{Index: index, Term: term, Data: data}, s.state.hard, s.state.entries[index-s.state.baseIndex:], configuration, stage)
}

// InstallSnapshot 持久化由共识层接纳的远端快照，不能自行证明发送者具有 Leader 资格。
// 仅接纳超过本地 Commit 的快照，保留当前任期与投票；匹配末尾任期时保留后缀。
// 调用期间输入不可修改，切换失败及清理错误的处理约定与 Compact 相同。
func (s *RaftStorage) InstallSnapshot(snapshot RaftSnapshot) error {
	return s.installSnapshot(snapshot, nil)
}

func (s *RaftStorage) installSnapshot(snapshot RaftSnapshot, stage func(string) error) error {
	if err := s.writable(); err != nil {
		return err
	}
	hard, suffix, configuration, err := s.prepareSnapshot(snapshot)
	if err != nil {
		return err
	}
	return s.rewriteSnapshot(snapshot, hard, suffix, configuration, stage)
}

func validateRaftSnapshot(snapshot RaftSnapshot) error {
	if snapshot.Index == 0 || snapshot.Term == 0 {
		return ErrInvalidSnapshot
	}
	data, _, err := splitRaftSnapshot(snapshot)
	if err != nil {
		return err
	}
	store, err := Restore(data)
	if err != nil {
		return err
	}
	if store.Index() != snapshot.Index {
		return ErrInvalidSnapshot
	}
	return nil
}

func (s *RaftStorage) prepareSnapshot(snapshot RaftSnapshot) (RaftHardState, []RaftEntry, *raftConfigurationProgress, error) {
	if err := validateRaftSnapshot(snapshot); err != nil {
		return RaftHardState{}, nil, nil, err
	}
	if len(s.config.Registration) != 0 {
		data, _, _ := splitRaftSnapshot(snapshot)
		store, _ := Restore(data) // 已由完整快照校验，安装前核对地址锚点。
		if err := checkStoreRegistration(s.config, store); err != nil {
			return RaftHardState{}, nil, nil, err
		}
	}
	hard := s.state.hard
	committedTerm := s.state.baseTerm
	if hard.Commit > s.state.baseIndex {
		committedTerm = s.state.entries[hard.Commit-s.state.baseIndex-1].Term
	}
	if snapshot.Index <= hard.Commit || snapshot.Term > hard.Term || snapshot.Term < committedTerm {
		return RaftHardState{}, nil, nil, ErrInvalidRaftUpdate
	}
	configuration, err := s.snapshotConfiguration(snapshot)
	if err != nil {
		return RaftHardState{}, nil, nil, err
	}
	if configuration != nil && len(configuration.admitted) != 0 {
		data, _, _ := splitRaftSnapshot(snapshot)
		store, _ := Restore(data)
		if err := checkAdmissionSnapshot(s.config, store, configuration); err != nil {
			return RaftHardState{}, nil, nil, err
		}
	}
	_, metadata, _ := splitRaftSnapshot(snapshot)
	var suffix []RaftEntry
	if snapshot.Index <= s.state.lastIndex() {
		term := s.state.entries[snapshot.Index-s.state.baseIndex-1].Term
		if term == snapshot.Term {
			// 同一位置和任期对应相同前缀，配置阶段也必须完全一致。
			target := *s
			target.state.hard.Commit = snapshot.Index
			expected, err := target.configurationAt(snapshot.Index)
			if err != nil {
				return RaftHardState{}, nil, nil, err
			}
			if !bytes.Equal(metadata, encodeRaftCheckpointConfiguration(expected)) {
				return RaftHardState{}, nil, nil, ErrRaftConfigurationConflict
			}
			suffix = s.state.entries[snapshot.Index-s.state.baseIndex:]
		}
	}
	hard.Commit = snapshot.Index
	if configuration != nil {
		// 切换恢复入口前验证保留后缀，不能发布会改变后缀配置含义的快照。
		// 业务条目已经在本地接纳，不重复复制，也不将整个后缀误当成一个 WAL 批次。
		progress := *configuration
		for _, entry := range suffix {
			if entry.Type != RaftEntryNormal {
				if err := progress.accept(entry, hard.Commit, s.config); err != nil {
					return RaftHardState{}, nil, nil, err
				}
			}
		}
	}
	return hard, suffix, configuration, nil
}

// rewriteSnapshot 共用快照发布与恢复入口切换，调用前已经确定保留后缀和最终状态。
func (s *RaftStorage) rewriteSnapshot(snapshot RaftSnapshot, target RaftHardState, suffix []RaftEntry, configuration *raftConfigurationProgress, stage func(string) error) error {
	data, _, err := splitRaftSnapshot(snapshot)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	if err := s.writeSnapshot(data, digest); err != nil {
		return err
	}
	notify := func(name string) error {
		if stage != nil {
			return stage(name)
		}
		return nil
	}
	if err := notify("snapshot"); err != nil {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	candidatePath := s.path + ".rewrite-" + hex.EncodeToString(nonce[:])
	candidate, err := CreateJournal(candidatePath)
	if err != nil {
		return err
	}
	defer func() {
		candidate.Close()
		os.Remove(candidatePath)
	}()
	if _, err := candidate.Append(encodeRaftConfig(s.config)); err != nil {
		return err
	}
	hard := target
	hard.Commit = snapshot.Index
	if _, err := candidate.Append(encodeRaftCheckpoint(snapshot.Index, snapshot.Term, hard, digest, encodeRaftCheckpointConfiguration(configuration))); err != nil {
		return err
	}
	start := 0
	for start < len(suffix) {
		end, size := start, raftUpdateHeaderBytes
		for end < len(suffix) && size+raftEntryHeaderBytes+len(suffix[end].Data) <= maxJournalRecordBytes {
			size += raftEntryHeaderBytes + len(suffix[end].Data)
			end++
		}
		hard.Commit = min(target.Commit, suffix[end-1].Index)
		if _, err := candidate.Append(encodeRaftUpdate(RaftUpdate{HardState: hard, Entries: suffix[start:end]})); err != nil {
			return err
		}
		start = end
	}
	if err := candidate.Close(); err != nil {
		return err
	}
	if err := notify("candidate"); err != nil {
		return err
	}
	// 固定锁文件跨 WAL 关闭与替换持有，其他框架实例不能在中间接管。
	s.failed = true
	if err := s.journal.Close(); err != nil {
		return err
	}
	if err := notify("closed"); err != nil {
		return err
	}
	if err := replaceJournal(candidatePath, s.path); err != nil {
		return err
	}
	if err := notify("published"); err != nil {
		return err
	}
	recovered := &RaftStorage{config: s.config, path: s.path}
	if err := recovered.openJournal(); err != nil {
		return err
	}
	s.journal, s.state, s.snapshot = recovered.journal, recovered.state, recovered.snapshot
	s.failed = false
	if err := notify("installed"); err != nil {
		return err
	}
	return s.Reclaim()
}

func isRaftCheckpoint(data []byte) bool {
	return len(data) >= 9 && string(data[:8]) == raftRecordMagic && data[8] == raftCheckpointRecord
}

func encodeRaftCheckpoint(index, term uint64, hard RaftHardState, digest [sha256.Size]byte, configuration []byte) []byte {
	data := append([]byte(raftRecordMagic), raftCheckpointRecord)
	for _, value := range []uint64{index, term, hard.Term, hard.Vote, hard.Commit} {
		data = binary.LittleEndian.AppendUint64(data, value)
	}
	data = append(data, digest[:]...)
	data = binary.LittleEndian.AppendUint32(data, uint32(len(configuration)))
	return append(data, configuration...)
}

func (s *RaftStorage) restoreCheckpoint(data []byte) error {
	if len(data) < raftCheckpointBytes || len(data) > raftCheckpointBytes+maxRaftCheckpointConfigurationBytes || !isRaftCheckpoint(data) || uint64(len(data)-raftCheckpointBytes) != uint64(binary.LittleEndian.Uint32(data[81:])) {
		return ErrInvalidRaftState
	}
	index, term := binary.LittleEndian.Uint64(data[9:]), binary.LittleEndian.Uint64(data[17:])
	hard := RaftHardState{Term: binary.LittleEndian.Uint64(data[25:]), Vote: binary.LittleEndian.Uint64(data[33:]), Commit: binary.LittleEndian.Uint64(data[41:])}
	if index == 0 || term == 0 || hard.Term < term || hard.Commit != index {
		return ErrInvalidRaftState
	}
	configuration, err := decodeRaftCheckpointConfiguration(data[raftCheckpointBytes:], s.config, index)
	if err != nil {
		return errors.Join(ErrInvalidRaftState, err)
	}
	if bootstrapStorage(s.config, configuration) && hard.Vote != 0 {
		return ErrInvalidRaftState
	}
	if configuration != nil {
		for _, r := range configuration.admitted {
			if r.term > term {
				return ErrInvalidRaftState
			}
		}
	}
	if hard.Vote != 0 {
		// 历史票也可能来自压缩位置之后、甚至已被覆盖的临时晋升，只校验可识别的成员身份。
		if !s.config.member(hard.Vote) && !configurationMember(s.config, configuration, hard.Vote) {
			return ErrInvalidRaftState
		}
	}
	var digest [sha256.Size]byte
	copy(digest[:], data[49:81])
	body, err := s.readSnapshot(digest, index)
	if err != nil {
		return err
	}
	if configuration != nil && len(configuration.admitted) != 0 {
		store, err := Restore(body)
		if err != nil {
			return err
		}
		if err := checkAdmissionSnapshot(s.config, store, configuration); err != nil {
			return err
		}
	}
	target := RaftStorage{config: s.config, state: raftPersistentState{baseIndex: index, baseTerm: term, configuration: configuration, baseConfiguration: configuration}}
	// 检查点中的票可能授予已退出的成员，恢复不能把历史投票当作新配置中的再次授票。
	target.state.hard.Term, target.state.hard.Vote = hard.Term, hard.Vote
	change, err := target.prepare(RaftUpdate{HardState: hard})
	if err != nil {
		return errors.Join(ErrInvalidRaftState, err)
	}
	target.state.install(change)
	s.state, s.snapshot = target.state, digest
	return nil
}

func (s *RaftStorage) snapshotPath(digest [sha256.Size]byte) string {
	return s.path + ".snapshot-" + hex.EncodeToString(digest[:])
}

func (s *RaftStorage) readSnapshot(digest [sha256.Size]byte, index uint64) ([]byte, error) {
	return s.readSnapshotPrefix(digest, index, nil)
}

func (s *RaftStorage) readSnapshotPrefix(digest [sha256.Size]byte, index uint64, prefix []byte) ([]byte, error) {
	data, err := readRaftSnapshotFilePrefix(s.snapshotPath(digest), prefix)
	if err != nil {
		return nil, err
	}
	body := data[len(prefix):]
	if len(body) > maxSnapshotBytes || sha256.Sum256(body) != digest {
		return nil, ErrInvalidSnapshot
	}
	store, err := Restore(body)
	if err != nil {
		return nil, err
	}
	if err := checkStoreRegistration(s.config, store); err != nil {
		return nil, err
	}
	if store.Index() != index {
		return nil, ErrInvalidSnapshot
	}
	return data, nil
}

func (s *RaftStorage) writeSnapshot(data []byte, digest [sha256.Size]byte) error {
	path := s.snapshotPath(digest)
	if existing, err := readRaftSnapshotFile(path); err == nil {
		if !bytes.Equal(existing, data) {
			return ErrInvalidSnapshot
		}
		return syncJournalDirectory(path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	temporary := s.path + ".staging-" + hex.EncodeToString(nonce[:])
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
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

func readRaftSnapshotFile(path string) ([]byte, error) {
	return readRaftSnapshotFilePrefix(path, nil)
}

func readRaftSnapshotFilePrefix(path string, prefix []byte) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() || info.Size() > maxSnapshotBytes || info.Size() < 0 {
		return nil, errors.Join(ErrInvalidSnapshot, file.Close())
	}
	// 已有文件受节点独占目录约束，按有界文件大小一次分配，不按读取增长反复复制。
	data := make([]byte, len(prefix)+int(info.Size()))
	copy(data, prefix)
	_, err = io.ReadFull(file, data[len(prefix):])
	return data, errors.Join(err, file.Close())
}

// Reclaim 只删除本恢复入口的旧快照及重写文件，不改动当前 WAL、锁和当前快照。
// 完成入口切换后才能调用；删除失败可以重试，不导致持久状态回退。
// 调用方须为节点提供独占目录，不得通过符号链接或硬链接建立第二个 WAL 入口。
func (s *RaftStorage) Reclaim() error {
	if err := s.writable(); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	base := filepath.Base(s.path)
	current := filepath.Base(s.snapshotPath(s.snapshot))
	for _, entry := range entries {
		name := entry.Name()
		if name == current || entry.IsDir() {
			continue
		}
		remove := false
		for _, item := range []struct {
			prefix string
			length int
		}{{base + ".snapshot-", 64}, {base + ".rewrite-", 32}, {base + ".staging-", 32}} {
			if strings.HasPrefix(name, item.prefix) && len(name) == len(item.prefix)+item.length {
				_, err := hex.DecodeString(name[len(item.prefix):])
				remove = err == nil
			}
		}
		if remove {
			if err := os.Remove(filepath.Join(filepath.Dir(s.path), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return syncJournalDirectory(s.path)
}
