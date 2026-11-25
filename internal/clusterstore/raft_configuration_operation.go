package clusterstore

import (
	"crypto/sha256"
	"errors"
	"slices"
	"time"

	"github.com/kercylan98/vivid"
)

var (
	ErrInvalidRaftConfigurationRequest = errors.New("invalid raft configuration request")
	ErrRaftConfigurationTimeout        = errors.New("raft configuration wait timed out")
)

// RaftRuntimeChangeConfiguration 只调整初始登记成员，ExpectedVersion 必须匹配当前稳定版本。
// 驱动自动推进两阶段；Timeout 为 0 时等待 5 秒，超时不撤销已开始的变更，也不自动重发请求。
type RaftRuntimeChangeConfiguration struct {
	ExpectedVersion  uint64
	Voters, Learners []uint64
	Timeout          time.Duration
}

// RaftRuntimeConfigurationResult 成功表示目标版本已经稳定并应用，不表示持续多数派可用。
// Index/Term 标识本次联合提案；ErrRaftOutcomeUnknown 要求查询实际配置，不能盲目重试。
type RaftRuntimeConfigurationResult struct {
	Version, Index, Term uint64
	Err                  error
}

type RaftRuntimeConfigurationRequest struct{}

// RaftRuntimeConfiguration 是本地已发布配置的副本，Pending 为尚未稳定完成的联合目标。
// 它不是线性一致查询或多数派授权；Applied 用于区分配置发布与业务应用位置。
type RaftRuntimeConfiguration struct {
	Stable  RaftConfig
	Pending *RaftConfig
	Applied uint64
	Err     error
}

func (a *RaftActor) configuration(ctx raftRuntimeContext) {
	result := RaftRuntimeConfiguration{Applied: a.applied, Err: a.available()}
	if result.Err == nil {
		result.Stable = a.node.config
		if progress := a.node.configuration; progress != nil {
			result.Stable = progress.stable
			if progress.jointIndex != 0 {
				pending := progress.stable
				pending.Version = progress.pending.Version
				pending.Voters, pending.Learners = slices.Clone(progress.pending.Voters), slices.Clone(progress.pending.Learners)
				result.Pending = &pending
			}
		}
		result.Stable.Voters, result.Stable.Learners = slices.Clone(result.Stable.Voters), slices.Clone(result.Stable.Learners)
	}
	ctx.Reply(result)
}

type raftConfigurationWait struct {
	sender   vivid.ActorRef
	target   [sha256.Size]byte
	result   RaftRuntimeConfigurationResult
	deadline time.Time
}

// raftConfigurationAdvance 只在串行队列内部生成，完成推进不依赖原请求的等待者。
type raftConfigurationAdvance struct{}

func configurationWaitTimeout(timeout time.Duration) time.Duration {
	if timeout == 0 {
		return 5 * time.Second
	}
	return timeout
}

func (n *RaftNode) prepareConfigurationEntry(kind RaftEntryType, data []byte) (*raftProposal, error) {
	record, err := decodeRaftConfigurationChange(data)
	if err != nil {
		return nil, err
	}
	last, err := n.storage.LastIndex()
	if err != nil {
		return nil, n.fail(err)
	}
	if last == ^uint64(0) {
		return nil, ErrRaftExhausted
	}
	hard := n.hard
	// 只有新旧两组均由本地一票满足时才原子提交，不能套用旧单投票组的快捷路径。
	if n.quorum().single(n.config.NodeID) && (kind == RaftEntryConfigurationFinal || len(record.Voters) == 1 && record.Voters[0] == n.config.NodeID) {
		hard.Commit = last + 1
	}
	proposal := &raftProposal{index: last + 1}
	if err := n.preparePersistence(&proposal.raftPersistence, hard, []RaftEntry{{Index: last + 1, Term: hard.Term, Type: kind, Data: data}}); err != nil {
		return nil, err
	}
	return proposal, nil
}

func (a *RaftActor) configurationAdvanceReady() bool {
	if a.available() != nil || a.node.role != RaftLeader {
		return false
	}
	progress := a.node.configuration
	return progress != nil && progress.jointIndex != 0 && progress.jointIndex <= a.node.hard.Commit && progress.finalIndex == 0
}

func (a *RaftActor) prepareConfigurationOperation(operation *raftOperation) bool {
	message, requested := operation.request.message.(RaftRuntimeChangeConfiguration)
	if !requested {
		if _, ok := operation.request.message.(raftConfigurationAdvance); !ok {
			return false
		}
	}
	var data []byte
	var err error
	kind := RaftEntryConfigurationFinal
	if requested {
		kind = RaftEntryConfiguration
		err = a.available()
		if err == nil && (message.Timeout < 0 || message.ExpectedVersion == 0 || operation.request.sender == nil || !validRaftMemberCount(len(message.Voters), len(message.Learners))) {
			err = ErrInvalidRaftConfigurationRequest
		}
		if err == nil && a.node.role != RaftLeader {
			err = ErrRaftNotLeader
		}
		if err == nil && a.configurationWait != nil {
			err = ErrRaftConfigurationInProgress
		}
		if err == nil && message.ExpectedVersion != a.node.configurationVersion() {
			err = ErrRaftConfigurationConflict
		}
		if err == nil {
			data, err = a.node.configurationData(message.Voters, message.Learners)
		}
	} else if a.configurationAdvanceReady() {
		data, err = a.node.configurationCompletionData()
	} else {
		return true
	}
	if err == nil {
		operation.proposal, err = a.node.prepareConfigurationEntry(kind, data)
	}
	if err != nil {
		if requested {
			operation.context.Reply(RaftRuntimeConfigurationResult{Err: err})
		}
		a.checkFailure()
		return true
	}
	if requested {
		record, _ := decodeRaftConfigurationChange(data) // 已由配置准备校验，等待记录只保存规范目标的指纹。
		target := a.node.config
		target.Version, target.Voters, target.Learners = record.Version, record.Voters, record.Learners
		a.configurationWait = &raftConfigurationWait{sender: operation.request.sender, target: raftConfigurationIdentity(target),
			result: RaftRuntimeConfigurationResult{Version: record.Version, Index: operation.proposal.index, Term: operation.proposal.hard.Term}, deadline: operation.request.admitted.Add(configurationWaitTimeout(message.Timeout))}
	}
	return true
}

func (a *RaftActor) finishConfigurationOperation(operation *raftOperation) {
	_, out, err := a.node.advanceProposal(operation.proposal)
	if err == nil {
		a.messages(&operation.context, out)
	} else if a.configurationWait != nil {
		a.endConfigurationWait(&operation.context, err)
	}
	a.checkFailure()
	a.apply(&operation.context)
	a.checkExecutions(&operation.context)
	a.checkReads(&operation.context)
}

func (a *RaftActor) checkConfigurationWait(ctx raftRuntimeContext) {
	wait := a.configurationWait
	if wait == nil {
		return
	}
	if !time.Now().Before(wait.deadline) {
		a.endConfigurationWait(ctx, ErrRaftConfigurationTimeout)
		return
	}
	err := a.available()
	if err == nil {
		progress := a.node.configuration
		// 完成记录可能同时移除本地 Leader，先确认已稳定的目标，再判断失权。
		if progress != nil && progress.jointIndex == 0 && progress.stable.Version == wait.result.Version && raftConfigurationIdentity(progress.stable) == wait.target && a.applied == a.node.hard.Commit {
			a.configurationWait = nil
			ctx.Tell(wait.sender, wait.result)
			return
		}
		if a.node.role != RaftLeader || a.node.hard.Term != wait.result.Term {
			err = ErrRaftNotLeader
		}
	}
	if err != nil {
		a.endConfigurationWait(ctx, err)
	}
}

func (a *RaftActor) endConfigurationWait(ctx raftRuntimeContext, err error) {
	wait := a.configurationWait
	if wait == nil {
		return
	}
	a.configurationWait = nil
	result := wait.result
	result.Err = errors.Join(ErrRaftOutcomeUnknown, err)
	ctx.Tell(wait.sender, result)
}
