package clusterstore

import (
	"encoding/hex"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/kercylan98/vivid"
)

// RaftObservationRequest 只在串行状态边界采样；NodeID非零时附带该目标的运维准备结果。
// 后台持久化未完成时沿用请求排队与超时，普通采样不返回引导凭据。
type RaftObservationRequest struct{ NodeID uint64 }

type ShardCapacity struct {
	SharedBytes         int
	SharedEntries       int
	CoordinationBytes   int
	CoordinationEntries int
	Limits              vivid.ClusterStorageOptions
}

// ShardReplicaProgress 的 Match 仅在 MatchKnown 时有效；Follower 不推断其他副本进度。
type ShardReplicaProgress struct {
	ID               uint64
	Address          string
	DataCenter       string
	Voter            bool
	OutgoingVoter    bool
	Learner          bool
	Bootstrapping    bool
	Match            uint64
	MatchKnown       bool
	SnapshotRequired bool
}

// ShardRequestMetrics 计量本副本已完成的读取、写入或执行复核，不包含客户端发现与传输。
// Duration 从运行时接纳到产生回执，包含排队、持久化及多数派等待；不推导分位数。
type ShardRequestMetrics struct {
	Completed, Succeeded, Conflict, NotLeader, Capacity, Timeout, Unknown, Invalid, Unavailable uint64
	Duration, MaxDuration                                                                       time.Duration
}

type ShardRequests struct {
	Read, Write, Validate ShardRequestMetrics
}

// ShardObservation 是本地完成点观察，不证明当前可用或提供后续写入授权。
type ShardObservation struct {
	Group                           string
	ObservedAt                      time.Time
	Status                          vivid.CoordinationStatus
	Configuration                   vivid.CoordinationConfiguration
	LastIndex, BaseIndex            uint64
	QueuedOperations                int
	QueuedBytes, PendingBytes       uint64
	PendingReads, PendingExecutions int
	Capacity                        ShardCapacity
	Replicas                        []ShardReplicaProgress
	Requests                        ShardRequests
	Preparation                     *CoordinationLearnerPreparation `json:",omitempty"`
	PreparationError                string                          `json:",omitempty"`
	Error                           string
}

type raftRequestStatistics struct {
	mu     sync.Mutex // 排队拒绝可与后台完成同时发生，固定三类统计不持有请求或业务键。
	values ShardRequests
}

func (a *RaftActor) observeRequest(write bool, control RaftControlOperation, err error, conflict bool, started ...time.Time) {
	defer a.recordRuntimeRequest(write, err, conflict, started...)
	statistics := &a.requestStatistics
	statistics.mu.Lock()
	defer statistics.mu.Unlock()
	sample := &statistics.values.Read
	if write {
		sample = &statistics.values.Write
	} else if control == RaftControlValidate {
		sample = &statistics.values.Validate
	}
	sample.Completed++
	if len(started) != 0 && !started[0].IsZero() {
		elapsed := max(0, time.Since(started[0]))
		sample.Duration += min(elapsed, time.Duration(1<<63-1)-sample.Duration)
		sample.MaxDuration = max(sample.MaxDuration, elapsed)
	}
	switch {
	case errors.Is(err, ErrRaftOutcomeUnknown):
		sample.Unknown++
	case errors.Is(err, ErrRaftExecutionTimeout), errors.Is(err, ErrRaftReadTimeout):
		sample.Timeout++
	case errors.Is(err, ErrRaftNotLeader):
		sample.NotLeader++
	case errors.Is(err, ErrRaftOperationCapacity), errors.Is(err, ErrRaftExecutionCapacity), errors.Is(err, ErrRaftReadCapacity), errors.Is(err, ErrRaftCapacity), errors.Is(err, ErrCapacity), errors.Is(err, ErrJournalCapacity):
		sample.Capacity++
	case errors.Is(err, ErrInvalidRaftExecution), errors.Is(err, ErrInvalidRaftRead), errors.Is(err, ErrInvalidCommand), errors.Is(err, ErrInvalidRaftControl):
		sample.Invalid++
	case err != nil:
		sample.Unavailable++
	case conflict:
		sample.Conflict++
	default:
		sample.Succeeded++
	}
}

func (a *RaftActor) observation(target ...uint64) ShardObservation {
	status := a.runtimeStatus()
	group, _ := RaftControlGroup(a.opts.Config)
	result := ShardObservation{Group: hex.EncodeToString(group[:]), ObservedAt: time.Now(),
		Status:    vivid.CoordinationStatus{ClusterName: a.opts.Config.GroupID, NodeID: status.ID, Role: vivid.CoordinationRole(status.Role), Term: status.Term, Leader: status.Leader, Commit: status.Commit, Applied: status.Applied, ConfigurationVersion: status.ConfigurationVersion, RegistrationRevision: status.RegistrationRevision, Learner: status.Learner, Joint: status.Joint, Removed: status.Removed, Bootstrapping: status.Bootstrapping},
		LastIndex: status.LastIndex, BaseIndex: status.BaseIndex, PendingBytes: status.PendingBytes, PendingReads: status.PendingReads, PendingExecutions: status.PendingExecutions}
	if status.Err != nil {
		result.Error = status.Err.Error()
	}
	if len(target) != 0 && target[0] != 0 {
		prepared := a.learnerPreparationStatus(target[0])
		if prepared.Err != nil {
			result.PreparationError = prepared.Err.Error()
		} else {
			result.Preparation = publicLearnerPreparation(prepared)
		}
	}
	if q := a.operations; q != nil {
		result.QueuedOperations, result.QueuedBytes = q.count, q.bytes
	}
	a.requestStatistics.mu.Lock()
	result.Requests = a.requestStatistics.values
	a.requestStatistics.mu.Unlock()
	if store := a.store; store != nil {
		result.Capacity = ShardCapacity{SharedBytes: store.businessBytes, SharedEntries: store.businessEntries, CoordinationBytes: store.bytes - store.businessBytes, CoordinationEntries: len(store.records) - store.businessEntries, Limits: store.storagePolicy()}
	}
	if a.node == nil {
		return result
	}
	quorum := a.node.quorum()
	stable := a.node.config
	result.Configuration = vivid.CoordinationConfiguration{ClusterName: a.opts.Config.GroupID, NodeID: status.ID, Applied: status.Applied, Replacement: a.replacementStatus()}
	if progress := a.node.configuration; progress != nil {
		stable = progress.stable
		if progress.jointIndex != 0 {
			result.Configuration.Pending = &vivid.CoordinationMembers{Version: progress.pending.Version, Voters: slices.Clone(progress.pending.Voters), Learners: slices.Clone(progress.pending.Learners)}
		}
	}
	result.Configuration.Stable = vivid.CoordinationMembers{Version: stable.Version, Voters: slices.Clone(stable.Voters), Learners: slices.Clone(stable.Learners)}
	registration := a.opts.Config.Registration
	if store := a.store; store != nil {
		if record, found := store.records[memberRegistrationKey]; found {
			registration, _ = decodeRegisteredMembers(record.Value)
		}
	}
	for _, id := range a.node.targets {
		replica := ShardReplicaProgress{ID: id, Voter: slices.Contains(quorum.incoming, id), OutgoingVoter: slices.Contains(quorum.outgoing, id), Bootstrapping: a.node.bootstrapReplica(id)}
		replica.Learner = !replica.Voter && !replica.OutgoingVoter && !replica.Bootstrapping
		for _, member := range registration {
			if member.ID == id {
				replica.Address = member.Address
				replica.DataCenter = member.DataCenter
				break
			}
		}
		if ref := a.opts.Routes[id]; replica.Address == "" && ref != nil {
			replica.Address = ref.GetAddress()
		}
		if id == status.ID {
			replica.Match, replica.MatchKnown = status.LastIndex, true
		} else if peer := a.node.peers[id]; status.Role == RaftLeader && peer != nil {
			replica.Match, replica.MatchKnown, replica.SnapshotRequired = peer.match, true, peer.snapshot
		}
		result.Replicas = append(result.Replicas, replica)
	}
	return result
}
