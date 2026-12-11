package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
)

// snapshotConfiguration 只检查完整位于首块内的配置，不加载或恢复业务内容。
// 接纳前和安装前共用检查，旧快照只确认已有前缀，不能替换本地已提交的配置。
func (s *RaftStorage) snapshotConfiguration(snapshot RaftSnapshot) (*raftConfigurationProgress, error) {
	_, metadata, err := splitRaftSnapshot(snapshot)
	if err != nil {
		return nil, err
	}
	configuration, err := decodeRaftCheckpointConfiguration(metadata, s.config, snapshot.Index)
	if err != nil {
		return nil, err
	}
	if configuration != nil {
		for _, r := range configuration.admitted {
			if r.term > snapshot.Term {
				return nil, ErrRaftConfigurationConflict
			}
		}
	}
	if snapshot.Index > s.state.hard.Commit {
		if configuration == nil {
			err = s.state.checkSnapshotConfiguration(snapshot.Index)
		} else {
			err = s.checkSnapshotProgress(configuration)
		}
	} else if snapshot.Index >= s.state.baseIndex {
		var expected *raftConfigurationProgress
		expected, err = s.configurationAt(snapshot.Index)
		if err == nil && !bytes.Equal(metadata, encodeRaftCheckpointConfiguration(expected)) {
			err = ErrRaftConfigurationConflict
		}
	}
	return configuration, err
}

const (
	raftSnapshotMagic       = "VIVIDSN1"
	raftSnapshotHeaderBytes = 28
	maxRaftSnapshotBytes    = maxSnapshotBytes + raftSnapshotHeaderBytes + maxRaftCheckpointConfigurationBytes
)

func isRaftConfigurationSnapshot(data []byte) bool {
	return len(data) >= 8 && string(data[:8]) == raftSnapshotMagic
}

// raftSnapshotPrefix 将配置与位置绑定；固定配置不增加封装或改变业务文件格式。
func raftSnapshotPrefix(index, term uint64, configuration []byte) []byte {
	if len(configuration) == 0 {
		return nil
	}
	data := make([]byte, raftSnapshotHeaderBytes+len(configuration))
	copy(data, raftSnapshotMagic)
	binary.LittleEndian.PutUint64(data[8:], index)
	binary.LittleEndian.PutUint64(data[16:], term)
	binary.LittleEndian.PutUint32(data[24:], uint32(len(configuration)))
	copy(data[raftSnapshotHeaderBytes:], configuration)
	return data
}

// splitRaftSnapshot 只拆分有界封装，借用输入；业务和配置的语义分别由各自解码器验证。
func splitRaftSnapshot(snapshot RaftSnapshot) (data, configuration []byte, err error) {
	data = snapshot.Data
	if !isRaftConfigurationSnapshot(data) {
		if len(data) > maxSnapshotBytes {
			return nil, nil, ErrInvalidSnapshot
		}
		return data, nil, nil
	}
	if len(data) < raftSnapshotHeaderBytes || len(data) > maxRaftSnapshotBytes || binary.LittleEndian.Uint64(data[8:]) != snapshot.Index || binary.LittleEndian.Uint64(data[16:]) != snapshot.Term {
		return nil, nil, ErrInvalidSnapshot
	}
	size := uint64(binary.LittleEndian.Uint32(data[24:]))
	if size == 0 || size > maxRaftCheckpointConfigurationBytes || uint64(len(data)) <= raftSnapshotHeaderBytes+size || uint64(len(data)) > raftSnapshotHeaderBytes+size+maxSnapshotBytes {
		return nil, nil, ErrInvalidSnapshot
	}
	end := raftSnapshotHeaderBytes + int(size)
	return data[end:], data[raftSnapshotHeaderBytes:end], nil
}

// raftSnapshotDigest 绑定完整封装与业务摘要，无须为元数据查询加载业务文件。
// 摘要用于完整性检查，不代替共识授权或身份认证。
func raftSnapshotDigest(prefix []byte, body [sha256.Size]byte) [sha256.Size]byte {
	if len(prefix) == 0 {
		return body
	}
	hash := sha256.New()
	hash.Write(prefix)
	hash.Write(body[:])
	var digest [sha256.Size]byte
	hash.Sum(digest[:0])
	return digest
}

func snapshotTransferDigest(snapshot RaftSnapshot) ([sha256.Size]byte, error) {
	data, configuration, err := splitRaftSnapshot(snapshot)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	var prefix []byte
	if len(configuration) != 0 {
		prefix = snapshot.Data[:len(snapshot.Data)-len(data)]
	}
	return raftSnapshotDigest(prefix, sha256.Sum256(data)), nil
}

// checkSnapshotProgress 不允许覆盖本地已提交的配置或撤销联合阶段。
// 快照可以跨过多个已完成版本；其授权仍由共识层负责，存储层不自行授予资格。
func (s *RaftStorage) checkSnapshotProgress(incoming *raftConfigurationProgress) error {
	committed, err := s.configurationAt(s.state.hard.Commit)
	if err != nil {
		return err
	}
	current := raftConfigurationProgress{stable: s.config}
	if committed != nil {
		current = *committed
	}
	if incoming.stable.Version < current.stable.Version {
		return ErrRaftConfigurationConflict
	}
	for _, r := range current.admitted {
		other := incoming.admission(r.reservation.ID)
		if other == nil || other.index != r.index || other.change.Version != r.change.Version || other.revision != r.revision || other.reservation != r.reservation || other.term != r.term || other.request != r.request || other.applied != r.applied {
			return ErrRaftConfigurationConflict
		}
	}
	if incoming.stable.Version == current.stable.Version {
		if raftConfigurationIdentity(incoming.stable) != raftConfigurationIdentity(current.stable) {
			return ErrRaftConfigurationConflict
		}
		if current.jointIndex != 0 && (incoming.jointIndex != current.jointIndex || !sameRaftConfigurationChange(incoming.pending, current.pending)) {
			return ErrRaftConfigurationConflict
		}
	}
	if current.jointIndex != 0 && incoming.stable.Version == current.pending.Version {
		target := current.stable
		target.Version, target.Voters, target.Learners = current.pending.Version, current.pending.Voters, current.pending.Learners
		if raftConfigurationIdentity(incoming.stable) != raftConfigurationIdentity(target) {
			return ErrRaftConfigurationConflict
		}
	}
	if incoming.jointIndex != 0 && incoming.jointIndex <= s.state.hard.Commit && (incoming.stable.Version != current.stable.Version || incoming.jointIndex != current.jointIndex || !sameRaftConfigurationChange(incoming.pending, current.pending)) {
		return ErrRaftConfigurationConflict
	}
	return nil
}
