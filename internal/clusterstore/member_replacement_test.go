package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func declareReplacement(t *testing.T, a *RaftActor, ctx *operationTestContext) vivid.CoordinationMemberReplacementStatus {
	t.Helper()
	a.opts.MaxPendingExecutions = 16
	ctx.message = CoordinationReplacementRequest{Request: vivid.CoordinationMemberReplacement{OldID: 1, LearnerID: 4}}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	r := operationReply(t, ctx).(vivid.CoordinationMemberReplacementStatus)
	require.Equal(t, vivid.CoordinationReplacementWaitingAdmission, r.Phase)
	require.False(t, a.node.member(4))
	return r
}

func TestMemberReplacement_PersistCancelCorrectAndRestore(t *testing.T) {
	a, ctx, _ := publicAdmissionDriver(t)
	first := declareReplacement(t, a, ctx)
	restored, err := Restore(a.store.Snapshot())
	require.NoError(t, err)
	require.Equal(t, a.store.Snapshot(), restored.Snapshot())
	// 重建状态机与共识核心，声明不依赖原等待者或Leader内存。
	a.node, err = NewRaftNode(a.storage)
	require.NoError(t, err)
	a.store, err = replayRaftStore(a.node, &Store{}, nil)
	require.NoError(t, err)
	a.applied = a.store.Index()
	require.Equal(t, &first, a.replacementStatus())
	_, err = a.node.Campaign()
	require.NoError(t, err)
	a.apply(ctx)
	require.Equal(t, &first, a.replacementStatus())
	before, _ := a.storage.LastIndex()
	ctx.message = CoordinationReplacementRequest{Request: vivid.CoordinationMemberReplacement{OldID: 1, LearnerID: 4}}
	a.OnReceive(ctx)
	require.ErrorIs(t, operationReply(t, ctx).(error), vivid.ErrorCoordinationConflict)
	after, _ := a.storage.LastIndex()
	require.Equal(t, before, after)
	ctx.message = CoordinationReplacementRequest{Request: vivid.CoordinationMemberReplacement{ExpectedRevision: first.Revision, Cancel: true}}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	cancelled := operationReply(t, ctx).(vivid.CoordinationMemberReplacementStatus)
	require.Equal(t, vivid.CoordinationReplacementCancelled, cancelled.Phase)
	ctx.message = CoordinationReplacementRequest{Request: vivid.CoordinationMemberReplacement{ExpectedRevision: cancelled.Revision, OldID: 1, LearnerID: 4}}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	corrected := operationReply(t, ctx).(vivid.CoordinationMemberReplacementStatus)
	require.Greater(t, corrected.Revision, cancelled.Revision)
	require.Equal(t, first.Phase, corrected.Phase)
	// 语义损坏即使重算校验和也不能恢复；普通写入不能覆盖专用记录。
	for _, op := range []Operation{Put, Delete} {
		_, err := EncodeCommand(Command{Operation: op, Key: memberReplacementKey})
		require.ErrorIs(t, err, ErrInvalidCommand)
	}
	a.store.records[memberReplacementKey] = Record{Value: []byte("bad"), Revision: corrected.Revision}
	_, err = Restore(a.store.Snapshot())
	require.ErrorIs(t, err, ErrInvalidSnapshot)
}

func TestMemberReplacement_AdmissionCatchupAndStale(t *testing.T) {
	a, ctx, m := publicAdmissionDriver(t)
	first := declareReplacement(t, a, ctx)
	require.False(t, a.replacementAdvanceReady(), "预留和复制不能授予投票权")
	publishAdmissionConfirmation(a, m)
	ctx.message = m
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	require.IsType(t, vivid.CoordinationConfigurationResult{}, operationReply(t, ctx))
	require.Equal(t, vivid.CoordinationReplacementWaitingCatchup, a.replacementStatus().Phase)
	require.False(t, a.replacementAdvanceReady(), "本任Learner尚未确认当前日志末尾")
	last, _ := a.storage.LastIndex()
	a.node.peers[4].match = last
	require.True(t, a.replacementAdvanceReady())
	// 任何其他配置版本都使原声明失效，之后角色相同也不能重启旧声明。
	original := a.node.configuration.stable
	a.node.configuration.stable.Version++
	require.Equal(t, vivid.CoordinationReplacementStale, a.replacementStatus().Phase)
	require.False(t, a.replacementAdvanceReady())
	a.node.configuration.stable = original
	a.node.role = RaftFollower
	require.False(t, a.replacementAdvanceReady())
	a.node.role = RaftLeader
	a.node.peers[4].match = 0
	ctx.message = CoordinationReplacementRequest{Request: vivid.CoordinationMemberReplacement{ExpectedRevision: first.Revision, Cancel: true}}
	a.OnReceive(ctx)
	finishConfigurationOperations(t, a, ctx)
	require.Equal(t, vivid.CoordinationReplacementCancelled, operationReply(t, ctx).(vivid.CoordinationMemberReplacementStatus).Phase)
	require.False(t, a.replacementAdvanceReady())
}

func TestMemberReplacement_EncodingAndSnapshotBinding(t *testing.T) {
	a, ctx, _ := publicAdmissionDriver(t)
	declareReplacement(t, a, ctx)
	r, _, err := a.store.replacement()
	require.NoError(t, err)
	encoded := r.encode()
	for i := range len(encoded) {
		_, err := decodeMemberReplacement(encoded[:i])
		require.Error(t, err)
	}
	decoded, err := decodeMemberReplacement(encoded)
	require.NoError(t, err)
	clear(encoded)
	require.Equal(t, r.oldID, decoded.oldID)
	require.Equal(t, r.base.Voters, decoded.base.Voters)
	snapshot := a.store.Snapshot()
	record := a.store.records[memberReplacementKey]
	changed := bytes.Clone(record.Value)
	changed[25]++
	a.store.records[memberReplacementKey] = Record{Value: changed, Revision: record.Revision}
	_, err = Restore(a.store.Snapshot())
	require.ErrorIs(t, err, ErrInvalidSnapshot)
	require.NotEqual(t, sha256.Sum256(snapshot), sha256.Sum256(a.store.Snapshot()))
}
