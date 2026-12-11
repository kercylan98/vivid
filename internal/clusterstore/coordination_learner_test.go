package clusterstore

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestCoordinationLearner_PublicTimeoutAndQuery(t *testing.T) {
	a, ctx := preparationDriver(t)
	gate := &storageSyncGate{journalFile: a.storage.journal.file, entered: make(chan struct{}), resume: make(chan struct{}), blockAt: 1}
	a.storage.journal.file = gate
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	ctx.message = NewCoordinationLearnerRequest(vivid.CoordinationLearnerRequest{ID: 5, Address: "node-e:9105"})
	a.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	ctx.message = NewCoordinationLearnerQuery(5)
	a.OnReceive(ctx)
	query := operationReply(t, ctx).(vivid.CoordinationLearnerPreparation)
	require.Equal(t, vivid.CoordinationLearnerUnregistered, query.Phase)
	require.Nil(t, query.Bootstrap, "刷盘中的准备不提前发布凭据")
	a.learnerPreparation.started = time.Now().Add(-time.Minute)
	a.checkLearnerPreparation(ctx)
	err := operationReply(t, ctx).(error)
	require.ErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	require.ErrorIs(t, err, vivid.ErrorCoordinationTimeout)
	var detail *vivid.CoordinationLearnerError
	require.ErrorAs(t, err, &detail)
	require.EqualValues(t, 5, detail.ID)
	require.Positive(t, detail.Index)
	require.Positive(t, detail.Term)
	close(gate.resume)
	finishConfigurationOperations(t, a, ctx)
	require.Empty(t, ctx.system.box.replies, "等待结束后不重复回复")
	ctx.message = NewCoordinationLearnerQuery(5)
	a.OnReceive(ctx)
	query = operationReply(t, ctx).(vivid.CoordinationLearnerPreparation)
	require.Equal(t, vivid.CoordinationLearnerRegistered, query.Phase)
	require.Nil(t, query.Bootstrap)
	ctx.message = NewCoordinationLearnerRequest(vivid.CoordinationLearnerRequest{ID: 5, Address: "node-e:9105"})
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	prepared := operationReply(t, ctx).(vivid.CoordinationLearnerPreparation)
	require.Equal(t, vivid.CoordinationLearnerReserved, prepared.Phase)
	require.NotNil(t, prepared.Bootstrap)
	prepared.Bootstrap.Address = "changed:9105"
	ctx.message = NewCoordinationLearnerQuery(5)
	a.OnReceive(ctx)
	query = operationReply(t, ctx).(vivid.CoordinationLearnerPreparation)
	require.Equal(t, "node-e:9105", query.Bootstrap.Address)
}

func TestCoordinationLearner_PublicRejection(t *testing.T) {
	a, ctx := preparationDriver(t)
	ctx.message = NewCoordinationLearnerRequest(vivid.CoordinationLearnerRequest{ID: 5, Address: "node-e:9105", Timeout: time.Second})
	request := raftOperationRequest{message: ctx.message, sender: ctx.sender, admitted: time.Now().Add(-time.Minute)}
	a.rejectOperation(ctx, request.message, request.expired())
	err := operationReply(t, ctx).(error)
	require.ErrorIs(t, err, vivid.ErrorCoordinationTimeout)
	require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	a.rejectOperation(ctx, NewCoordinationLearnerQuery(5), ErrRaftRuntimeClosed)
	require.ErrorIs(t, operationReply(t, ctx).(error), vivid.ErrorCoordinationUnavailable)
	// 已接纳或退休后的查询不重新签发首次创建凭据，原 WAL 恢复沿用调用方保存的身份。
	for _, phase := range []RaftLearnerPreparationPhase{RaftLearnerAdmitted, RaftLearnerRemoved} {
		a.replyLearnerPreparation(ctx, ctx.sender, RaftRuntimeLearnerPreparation{ID: 5, Phase: phase, Config: RaftConfig{Bootstrap: &RaftBootstrap{Address: "node-e:9105"}}}, true)
		result := operationReply(t, ctx).(vivid.CoordinationLearnerPreparation)
		require.Equal(t, vivid.CoordinationLearnerPhase(phase), result.Phase)
		require.Nil(t, result.Bootstrap)
	}
}
