package actor

import (
	"github.com/kercylan98/vivid/internal/clusterstore"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestSystem_CoordinationReplacementTCPResumeAndRetirement(t *testing.T) {
	address, targetAddress := admissionSystemAddress(t), admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "old.wal"), address)
	source := coordinationTestSystem(t, o, vivid.WithActorSystemDefaultAskTimeout(time.Nanosecond))
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	prepared, err := source.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 4, Address: targetAddress}).Result()
	require.NoError(t, err)
	intent, err := source.replaceCoordinationMember(vivid.CoordinationMemberReplacement{OldID: 1, LearnerID: 4}).Result()
	require.NoError(t, err)
	require.Equal(t, vivid.CoordinationReplacementWaitingAdmission, intent.Phase)
	// 在目标启动前关闭原Leader；恢复后无需重新声明替换意图。
	require.NoError(t, source.Stop(3*time.Second))
	o.Create = false
	source = coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	configuration, err := source.coordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, &intent, configuration.Replacement)
	targetOptions := o
	targetOptions.NodeID, targetOptions.Path, targetOptions.Create, targetOptions.Bootstrap = 4, filepath.Join(t.TempDir(), "new.wal"), true, prepared.Bootstrap
	target := coordinationTestSystem(t, targetOptions, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, target.Start())
	_, err = source.admitCoordinationLearner(clusterstore.CoordinationLearnerAdmission{ID: 4, ReservationRevision: prepared.ReservationRevision, ExpectedVersion: 1}).Result()
	require.NoError(t, err)
	// 真实TCP的持久化复制确认触发晋升和联合完成，无人工Match或投票。
	var observed vivid.CoordinationConfiguration
	defer func() {
		if t.Failed() {
			old, _ := source.coordinationStatus(time.Second).Result()
			fresh, _ := target.coordinationStatus(time.Second).Result()
			t.Logf("old=%+v new=%+v cfg=%+v replacement=%+v", old, fresh, observed, observed.Replacement)
		}
	}()
	require.Eventually(t, func() bool {
		c, e := target.coordinationConfiguration(time.Second).Result()
		observed = c
		return e == nil && c.Pending == nil && c.Stable.Version == 3 && len(c.Stable.Voters) == 1 && c.Stable.Voters[0] == 4 && c.Replacement != nil && c.Replacement.Phase == vivid.CoordinationReplacementCompleted
	}, 8*time.Second, 10*time.Millisecond)
	waitCoordinationLeader(t, target)
	require.NoError(t, source.Stop(3*time.Second))
	source = coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, source.Start())
	status, err := source.coordinationStatus(time.Second).Result()
	require.NoError(t, err)
	require.True(t, status.Removed)
	_, err = source.replaceCoordinationMember(vivid.CoordinationMemberReplacement{ExpectedRevision: intent.Revision, Cancel: true}).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotLeader)
	// 新Leader重启继续保存完成观察，旧编号不会因启动声明重新获得投票权。
	require.NoError(t, target.Stop(3*time.Second))
	targetOptions.Create = false
	target = coordinationTestSystem(t, targetOptions, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true)))
	require.NoError(t, target.Start())
	waitCoordinationLeader(t, target)
	configuration, err = target.coordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, vivid.CoordinationReplacementCompleted, configuration.Replacement.Phase)
	require.Equal(t, intent.Revision, configuration.Replacement.Revision)
}

func TestSystem_CoordinationReplacementValidation(t *testing.T) {
	s := NewSystem()
	_, err := s.replaceCoordinationMember(vivid.CoordinationMemberReplacement{}).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, s.Start())
	t.Cleanup(func() { s.Stop(time.Second) })
	_, err = s.replaceCoordinationMember(vivid.CoordinationMemberReplacement{OldID: 1, LearnerID: 4}).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
	for _, r := range []vivid.CoordinationMemberReplacement{{}, {OldID: 1, LearnerID: 1}, {Cancel: true}, {OldID: 1, LearnerID: 4, Timeout: -1}} {
		require.Error(t, r.Validate())
	}
}
