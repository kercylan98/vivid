package clusterstore

import (
	"crypto/sha256"
	"io"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func publicAdmissionDriver(t *testing.T) (*RaftActor, *operationTestContext, RaftRuntimeAdmitLearner) {
	t.Helper()
	a, ctx := preparationDriver(t)
	ctx.message = RaftRuntimePrepareLearner{ID: 4, Address: "node-d:9104"}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	r := preparationResult(t, ctx)
	require.NoError(t, r.Err)
	publishBootstrapReplicas(t, a.node, a.store)
	m := NewCoordinationLearnerAdmission(CoordinationLearnerAdmission{ID: 4, ExpectedVersion: 1, ReservationRevision: r.ReservationRevision})
	return a, ctx, m
}

func TestClusterNodeAdmission_BindsCurrentConfiguration(t *testing.T) {
	a, ctx, expected := publicAdmissionDriver(t)
	ctx.message = NewClusterNodeAdmission(expected.ID, time.Second)
	a.OnReceive(ctx)
	require.NotNil(t, a.configurationWait)
	require.Equal(t, expected.ExpectedVersion, a.configurationWait.admission.ExpectedVersion)
	require.Equal(t, expected.reservationRevision, a.configurationWait.admission.reservationRevision)
	// 自动绑定只发生一次，等待目标确认期间不能追随不同的预留或配置。
	publishAdmissionConfirmation(a, expected)
	a.nextOperation(ctx)
	finishConfigurationOperations(t, a, ctx)
	require.EqualValues(t, 2, operationReply(t, ctx).(vivid.CoordinationConfigurationResult).Version)
}

func TestClusterNodeAdmission_DoesNotFollowChangedConfiguration(t *testing.T) {
	a, ctx, expected := publicAdmissionDriver(t)
	ctx.message = NewClusterNodeAdmission(expected.ID, time.Second)
	a.OnReceive(ctx)
	require.NotNil(t, a.configurationWait)
	before := raftJournalImage(t, a.storage)
	a.node.config.Version++
	a.checkConfigurationWait(ctx)
	require.ErrorIs(t, operationReply(t, ctx).(error), vivid.ErrorCoordinationConflict)
	require.Nil(t, a.configurationWait)
	require.Equal(t, before, raftJournalImage(t, a.storage), "自动绑定不自动改用其他配置或重发写入")
}

// publishAdmissionConfirmation 仅驱动管理等待的边界；真实往返由TCP用例覆盖。
func publishAdmissionConfirmation(a *RaftActor, m RaftRuntimeAdmitLearner) {
	record := a.store.records[learnerReservationKey(m.ID)]
	a.learnerConfirmations = map[uint64]learnerConfirmation{m.ID: {term: a.node.hard.Term, request: 1, revision: record.Revision, applied: record.Revision, digest: sha256.Sum256(record.Value)}}
	a.node.peers[m.ID] = &raftPeer{match: record.Revision, next: record.Revision + 1}
}

func TestCoordinationAdmission_WaitTimeoutAndContinue(t *testing.T) {
	a, ctx, m := publicAdmissionDriver(t)
	before := raftJournalImage(t, a.storage)
	ctx.message = m
	a.OnReceive(ctx)
	require.NotNil(t, a.configurationWait)
	require.Zero(t, a.configurationWait.result.Index)
	require.Equal(t, before, raftJournalImage(t, a.storage))
	// 等确认时占用唯一配置名额，但不阻塞普通操作或查询。
	ctx.message = m
	a.OnReceive(ctx)
	require.ErrorIs(t, operationReply(t, ctx).(error), vivid.ErrorCoordinationChangeInProgress)
	ctx.message = NewCoordinationLearnerQuery(4)
	a.OnReceive(ctx)
	require.Equal(t, CoordinationLearnerReserved, operationReply(t, ctx).(CoordinationLearnerPreparation).Phase)
	a.configurationWait.deadline = time.Now().Add(-time.Second)
	a.checkConfigurationWait(ctx)
	err := operationReply(t, ctx).(error)
	require.ErrorIs(t, err, vivid.ErrorCoordinationTimeout)
	require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	require.Equal(t, before, raftJournalImage(t, a.storage))
	ctx.message = m
	a.OnReceive(ctx)
	deadline := a.configurationWait.deadline
	publishAdmissionConfirmation(a, m)
	a.nextOperation(ctx)
	require.Equal(t, deadline, a.configurationWait.deadline, "确认后不能重置预算")
	finishConfigurationOperations(t, a, ctx)
	result := operationReply(t, ctx).(vivid.CoordinationConfigurationResult)
	require.EqualValues(t, 2, result.Version)
	require.Positive(t, result.Index)
	require.True(t, a.node.member(4))
	require.Equal(t, RaftLearnerAdmitted, a.learnerPreparationStatus(4).Phase)
	last, _ := a.storage.LastIndex()
	ctx.message = m
	a.OnReceive(ctx)
	require.ErrorIs(t, operationReply(t, ctx).(error), vivid.ErrorCoordinationConflict)
	again, _ := a.storage.LastIndex()
	require.Equal(t, last, again)
}

func TestCoordinationAdmission_BindingAndLeadership(t *testing.T) {
	for _, kind := range []string{"reservation", "version", "leadership", "close", "queued"} {
		t.Run(kind, func(t *testing.T) {
			a, ctx, m := publicAdmissionDriver(t)
			before := raftJournalImage(t, a.storage)
			want := vivid.ErrorCoordinationConflict
			switch kind {
			case "reservation":
				m.reservationRevision++
			case "version":
				m.ExpectedVersion++
			}
			if kind == "queued" {
				r := raftOperationRequest{message: m, sender: ctx.sender, admitted: time.Now().Add(-time.Minute)}
				a.operations.queue[a.operations.head], a.operations.count = r, 1
				a.nextOperation(ctx)
				want = vivid.ErrorCoordinationTimeout
			} else {
				ctx.message = m
				a.OnReceive(ctx)
			}
			if kind == "leadership" {
				a.node.follow(0)
				a.checkConfigurationWait(ctx)
				want = vivid.ErrorCoordinationNotLeader
			}
			if kind == "close" {
				ctx.message = new(vivid.OnKill)
				a.OnReceive(ctx)
				want = vivid.ErrorCoordinationUnavailable
			}
			err := operationReply(t, ctx).(error)
			require.ErrorIs(t, err, want)
			require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
			require.Nil(t, a.configurationWait)
			if kind != "close" {
				require.Equal(t, before, raftJournalImage(t, a.storage))
			}
		})
	}
}

func TestCoordinationAdmission_ProposalUnknown(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "timeout", true: "storage"}[fail], func(t *testing.T) {
			a, ctx, m := publicAdmissionDriver(t)
			ctx.message = m
			a.OnReceive(ctx)
			publishAdmissionConfirmation(a, m)
			gate := &storageSyncGate{journalFile: a.storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
			a.storage.journal.file = gate
			t.Cleanup(func() {
				select {
				case <-gate.resume:
				default:
					close(gate.resume)
				}
			})
			if fail {
				gate.journalFile = &failingJournalFile{journalFile: gate.journalFile, syncErr: io.ErrUnexpectedEOF}
			}
			a.nextOperation(ctx)
			waitStorageSave(t, gate.entered)
			if !fail {
				a.configurationWait.deadline = time.Now().Add(-time.Second)
				a.checkConfigurationWait(ctx)
				err := operationReply(t, ctx).(error)
				require.ErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
				require.ErrorIs(t, err, vivid.ErrorCoordinationTimeout)
				var detail *vivid.CoordinationChangeError
				require.ErrorAs(t, err, &detail)
				require.Positive(t, detail.Index)
			}
			close(gate.resume)
			finishConfigurationOperations(t, a, ctx)
			if fail {
				err := operationReply(t, ctx).(error)
				require.ErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			} else {
				require.True(t, a.node.member(4))
				require.Empty(t, ctx.system.box.replies, "未知回执之后不能再回复成功")
			}
		})
	}
}
