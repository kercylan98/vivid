package clusterstore

import "crypto/sha256"

// RaftRuntimeBootstrapRequest 从本地已应用预留取得固定引导身份，不登记或接纳目标。
// 仅用于可信管理交接；查询不是线性一致读，不能授权失盘重建或编号复用。
type RaftRuntimeBootstrapRequest struct{ ID uint64 }

// RaftRuntimeBootstrap 的 Config 包含原组地址锚点与目标地址，可用于首次启动或恢复原 WAL。
// 登记追加不改变 Config；Admitted/Removed 只是本地角色观察，不是新建存储的授权。
type RaftRuntimeBootstrap struct {
	Config               RaftConfig
	ReservationRevision  uint64
	RegistrationRevision uint64
	Applied              uint64
	Admitted, Removed    bool
	Err                  error
}

// reservedRaftBootstrap 始终使用首次预留中的登记依据，不以当前登记替换目标的 WAL 身份。
// 来源可以是后来接纳的节点，导出时仍保留原组角色及地址锚点，不继承来源的 Bootstrap。
func (s *Store) reservedRaftBootstrap(initial RaftConfig, id uint64) (RaftConfig, uint64, error) {
	config, err := normalizeRaftConfig(initial)
	if err != nil || config.Version != 1 || len(config.Registration) == 0 || id == 0 || config.member(id) {
		return RaftConfig{}, 0, ErrInvalidRaftBootstrap
	}
	registration, exists := s.records[memberRegistrationKey]
	if !exists || registration.Revision == 0 || registration.Revision > s.Index() || checkInitialRegistration(config, registration.Value) != nil || checkBootstrapRegistration(config, registration) != nil {
		return RaftConfig{}, 0, ErrInvalidRaftBootstrap
	}
	if config.Bootstrap != nil && registration.Revision < config.Bootstrap.Revision {
		return RaftConfig{}, 0, ErrInvalidRaftBootstrap
	}
	record, exists := s.records[learnerReservationKey(id)]
	if !exists || record.Revision > s.Index() {
		return RaftConfig{}, 0, ErrInvalidRaftBootstrap
	}
	r, err := decodeLearnerReservation(record.Value)
	if err != nil || r.ID != id || record.Revision <= r.RegistrationRevision || registration.Revision < r.RegistrationRevision || checkLearnerReservationIdentity(config, record.Value) != nil {
		return RaftConfig{}, 0, ErrInvalidRaftBootstrap
	}
	members, err := decodeRegisteredMembers(registration.Value)
	if err != nil || !r.registered(members) || registration.Revision == r.RegistrationRevision && sha256.Sum256(registration.Value) != r.RegistrationDigest {
		return RaftConfig{}, 0, ErrInvalidRaftBootstrap
	}
	config.NodeID = id
	config.Bootstrap = &RaftBootstrap{Address: r.Address, DataCenter: r.DataCenter, Revision: r.RegistrationRevision, Digest: r.RegistrationDigest}
	return config, record.Revision, nil
}

func (a *RaftActor) bootstrap(ctx raftRuntimeContext, id uint64) {
	result := RaftRuntimeBootstrap{Applied: a.applied, Err: a.available()}
	if result.Err == nil {
		result.Config, result.ReservationRevision, result.Err = a.store.reservedRaftBootstrap(a.opts.Config, id)
		if result.Err == nil {
			result.RegistrationRevision = a.store.records[memberRegistrationKey].Revision
			result.Admitted = a.node.configuration.admission(id) != nil
			result.Removed = result.Admitted && !a.node.member(id)
		}
	}
	ctx.Reply(result)
}
