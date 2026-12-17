package clusterstore

import (
	"bytes"

	"github.com/kercylan98/vivid"
)

// checkInitialRegistration 将已提交登记锚定到原启动声明，不把登记表当成投票配置。
func checkInitialRegistration(config RaftConfig, data []byte) error {
	if len(config.Registration) == 0 {
		return nil
	}
	command, err := RegisterMembersCommand(0, config.Registration)
	if err != nil || !validMemberRegistration(data) || !extendsMemberRegistration(command.Value, data) {
		return ErrRaftIdentity
	}
	return nil
}

type raftRegistrationAdvance struct{}

func checkStoreRegistration(config RaftConfig, store *Store) error {
	if store.storagePolicy() != config.Storage.Effective() || store.manifest != SnapshotIdentity(config) {
		return ErrRaftIdentity
	}
	if record, exists := store.records[memberRegistrationKey]; exists {
		if err := checkInitialRegistration(config, record.Value); err != nil {
			return err
		}
		if err := checkBootstrapRegistration(config, record); err != nil {
			return err
		}
		if config.Bootstrap != nil && store.Index() >= config.Bootstrap.Revision && record.Revision < config.Bootstrap.Revision {
			return ErrRaftIdentity
		}
	} else if config.Bootstrap != nil && store.Index() >= config.Bootstrap.Revision {
		return ErrRaftIdentity
	}
	if len(store.reservations) != 0 {
		group := raftGroupToken(config)
		for _, key := range store.reservations {
			reservation, err := decodeLearnerReservation(store.records[key].Value)
			if err != nil || len(config.Registration) == 0 || reservation.Group != group || config.member(reservation.ID) {
				return ErrRaftIdentity
			}
		}
	}
	return nil
}

// registrationAdvanceReady 只在未建立登记的 Leader 上提出初始表；已有未提交初始化沿用原日志。
func (a *RaftActor) registrationAdvanceReady() bool {
	if len(a.registration) == 0 || a.available() != nil || a.node.role != RaftLeader || a.registrationRevision != 0 {
		return false
	}
	if _, exists := a.store.records[memberRegistrationKey]; exists {
		return false
	}
	if a.storage == nil {
		return false
	}
	for _, entry := range a.storage.state.entries {
		if entry.Index <= a.node.hard.Commit || entry.Type != RaftEntryNormal {
			continue
		}
		command, err := DecodeCommand(entry.Data)
		if err == nil && command.Operation == RegisterMembers && command.ExpectedRevision == 0 && bytes.Equal(command.Value, a.registration) {
			return false
		}
	}
	return true
}

func (a *RaftActor) prepareRegistrationOperation(operation *raftOperation) bool {
	if _, ok := operation.request.message.(raftRegistrationAdvance); !ok {
		return false
	}
	if !a.registrationAdvanceReady() {
		return true
	}
	data, err := EncodeCommand(Command{Operation: RegisterMembers, Key: memberRegistrationKey, Value: a.registration})
	if err == nil {
		operation.proposal, err = a.node.prepareProposal(data)
	}
	if err != nil {
		a.checkFailure()
	}
	return true
}

func (a *RaftActor) finishRegistrationOperation(operation *raftOperation) {
	_, out, err := a.node.advanceProposal(operation.proposal)
	if err != nil {
		a.fail(err)
		return
	}
	a.messages(&operation.context, out)
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}

// publishRegistration 在提交、应用及完整引用构造后一次发布联络表与登记版本。
// 引用只提供地址与路径，不能代替当前成员、启动身份或投票资格检查。
func (a *RaftActor) publishRegistration(ctx raftRuntimeContext) {
	if len(a.registration) == 0 {
		return
	}
	record, exists := a.store.records[memberRegistrationKey]
	if !exists || record.Revision == a.registrationRevision {
		return
	}
	if a.opts.Config.Bootstrap != nil && record.Revision < a.opts.Config.Bootstrap.Revision {
		return
	}
	if !validMemberRegistration(record.Value) || !extendsMemberRegistration(a.registration, record.Value) {
		a.fail(ErrRaftIdentity)
		return
	}
	routes, err := a.registrationRoutes(ctx, record.Value)
	if err != nil {
		a.fail(err)
		return
	}
	bootstrap, err := a.node.prepareBootstrapReplicas(a.store)
	if err != nil {
		a.fail(err)
		return
	}
	a.node.publishBootstrapReplicas(bootstrap)
	a.opts.Routes = routes
	a.registrationRevision = record.Revision
}

// registrationRoutes 保留已有引用，只在低频登记变化时构造新引用，不触发拨号或创建 Actor。
// 候选表完全独立，任一构造或校验失败都不能留下部分成员，也不能覆盖旧引用。
func (a *RaftActor) registrationRoutes(ctx raftRuntimeContext, data []byte) (map[uint64]vivid.ActorRef, error) {
	members, err := decodeRegisteredMembers(data)
	if err != nil {
		return nil, err
	}
	local := a.opts.Routes[a.opts.Config.NodeID]
	if local == nil {
		return nil, ErrInvalidRaftConfig
	}
	path := local.GetPath()
	if path == "" {
		return nil, ErrInvalidRaftConfig
	}
	routes := make(map[uint64]vivid.ActorRef, len(members))
	for _, member := range members {
		ref := a.opts.Routes[member.ID]
		if ref == nil {
			ref, err = ctx.System().CreateRef(member.Address, path)
			if err != nil {
				return nil, err
			}
			if ref != nil {
				ref = ref.Clone()
			}
		}
		if ref == nil || ref.IsVirtual() || ref.GetAddress() != member.Address || ref.GetPath() != path || len(ref.String()) > maxRaftRouteBytes {
			return nil, ErrInvalidRaftConfig
		}
		routes[member.ID] = ref
	}
	for id := range a.opts.Routes {
		if routes[id] == nil {
			return nil, ErrMemberRegistrationConflict
		}
	}
	return routes, nil
}
