package clusterstore

import "bytes"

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
	if record, exists := store.records[memberRegistrationKey]; exists {
		return checkInitialRegistration(config, record.Value)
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

// publishRegistration 在已提交应用后发布登记版本；现有路由不可因新登记而擅自变更。
// 未知编号的引用构造、通信引导和复制资格尚未开放，不能仅凭本地表扩张 Routes。
func (a *RaftActor) publishRegistration() {
	if len(a.registration) == 0 {
		return
	}
	record, exists := a.store.records[memberRegistrationKey]
	if !exists || record.Revision == a.registrationRevision {
		return
	}
	if !validMemberRegistration(record.Value) || !extendsMemberRegistration(a.registration, record.Value) {
		a.fail(ErrRaftIdentity)
		return
	}
	a.registrationRevision = record.Revision
}
