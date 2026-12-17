package clusterstore

import (
	"crypto/sha256"
	"errors"
)

var ErrInvalidRaftBootstrap = errors.New("invalid raft replica bootstrap identity")

// RaftBootstrap 绑定一次已提交登记中的目标身份，不授予成员或投票资格。
// Revision/Digest 标识引导依据；目标在完成显式接纳前始终是只接收副本。
type RaftBootstrap struct {
	Address    string
	DataCenter string
	Revision   uint64
	Digest     [sha256.Size]byte
}

// PrepareRaftBootstrap 从本地已应用登记准备接收副本身份，不创建文件或改变原节点。
// 调用方须从可信原组取得该结果；本地查询和摘要不构成远端多数派证明或认证。
func (s *Store) PrepareRaftBootstrap(initial RaftConfig, id uint64) (RaftConfig, error) {
	initial, err := normalizeRaftConfig(initial)
	if err != nil || initial.Bootstrap != nil || len(initial.Registration) == 0 || initial.Version != 1 || id == 0 || initial.member(id) {
		return RaftConfig{}, ErrInvalidRaftBootstrap
	}
	record, exists := s.records[memberRegistrationKey]
	if !exists || record.Revision == 0 || record.Revision > s.Index() || checkInitialRegistration(initial, record.Value) != nil {
		return RaftConfig{}, ErrInvalidRaftBootstrap
	}
	members, err := decodeRegisteredMembers(record.Value)
	if err != nil {
		return RaftConfig{}, ErrInvalidRaftBootstrap
	}
	for _, member := range members {
		if member.ID == id {
			initial.NodeID = id
			initial.Bootstrap = &RaftBootstrap{Address: member.Address, DataCenter: member.DataCenter, Revision: record.Revision, Digest: sha256.Sum256(record.Value)}
			return initial, nil
		}
	}
	return RaftConfig{}, ErrInvalidRaftBootstrap
}

func (c RaftConfig) bootstrapping() bool { return c.Bootstrap != nil }

// checkBootstrapRegistration 仅在消费到引导登记版本后核对目标，历史登记不会提前完成引导。
func checkBootstrapRegistration(config RaftConfig, record Record) error {
	bootstrap := config.Bootstrap
	if bootstrap == nil || record.Revision < bootstrap.Revision {
		return nil
	}
	if record.Revision == bootstrap.Revision && sha256.Sum256(record.Value) != bootstrap.Digest {
		return ErrRaftIdentity
	}
	members, err := decodeRegisteredMembers(record.Value)
	if err != nil {
		return err
	}
	for _, member := range members {
		if member.ID == config.NodeID && member.Address == bootstrap.Address && member.DataCenter == bootstrap.DataCenter {
			return nil
		}
	}
	return ErrRaftIdentity
}
