package clusteradmin_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/clusteradmin"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestMigrationPlan_PersistentIntentAndLocalRetirement(t *testing.T) {
	addresses := map[uint64]string{1: nodeAddress(t), 4: nodeAddress(t)}
	declaration := vivid.ClusterShardingOptions{Shards: []vivid.ClusterShardOptions{{Voters: []uint64{1}}, {Voters: []uint64{1}}}}
	sourceOptions := declaration
	sourceOptions.NodeID, sourceOptions.Path, sourceOptions.Create = 1, filepath.Join(t.TempDir(), "source"), true
	start := func(local vivid.ClusterShardingOptions) (vivid.PrimaryActorSystem, *clusteradmin.Client) {
		system := bootstrap.NewActorSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()),
			vivid.WithActorSystemRemoting(addresses[local.NodeID]),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("migration-plan"),
				vivid.WithActorSystemClusterBootstrap(true), vivid.WithActorSystemClusterLaunchDelay(0),
				vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: addresses[1]}),
				vivid.WithActorSystemClusterSharding(local)))
		require.NoError(t, system.Start())
		t.Cleanup(func() {
			err := system.Stop(5 * time.Second)
			if !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
				require.NoError(t, err)
			}
		})
		client, err := clusteradmin.New(system)
		require.NoError(t, err)
		return system, client
	}
	source, admin := start(sourceOptions)
	for id := range uint32(2) {
		selected, err := admin.Shard(id)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := selected.Check(ctx)
			return err == nil
		}, 5*time.Second, 10*time.Millisecond)
	}
	report, err := admin.Retirement(context.Background())
	require.NoError(t, err)
	require.False(t, report.ReadyToStop)
	require.Len(t, report.Groups, 2, "没有控制副本时不应捏造控制组失败")
	require.Contains(t, report.Blockers, "virtual_hosting_not_drained")
	require.False(t, report.VirtualActors.Draining, "检查不得开始排空")
	_, err = admin.Retirement(nil)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	selected, err := admin.Shard(0)
	require.NoError(t, err)
	_, err = selected.Retirement(context.Background())
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = admin.Retirement(canceled)
	require.ErrorIs(t, err, context.Canceled)
	_, err = selected.PlanMigration(1, 1)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	_, err = selected.PlanMigration(1, 4, 0)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	plan, err := selected.PlanMigration(1, 4)
	require.NoError(t, err)
	require.Equal(t, "prepare_target", plan.NextAction)
	require.Equal(t, plan.Observation.Status.Applied, plan.Target.Applied)
	prepared := make(map[uint32]*vivid.CoordinationBootstrap)
	intents := make(map[uint32]vivid.CoordinationMemberReplacementStatus)
	for id := range uint32(2) {
		shard, _ := admin.Shard(id)
		preparation, err := shard.PrepareNode(clusteradmin.NodeRequest{ID: 4, Address: addresses[4]}).Result()
		require.NoError(t, err)
		prepared[id] = preparation.Bootstrap
		plan, err := shard.PlanMigration(1, 4)
		require.NoError(t, err)
		require.Equal(t, "declare_replacement", plan.NextAction)
		require.Equal(t, plan.Observation.Status.Applied, plan.Target.Applied, "准备与副本状态必须来自同一完成点")
		require.NotNil(t, plan.Target.Bootstrap)
		plan.Target.Bootstrap.Digest[0] ^= 1
		fresh, err := shard.PlanMigration(1, 4)
		require.NoError(t, err)
		require.Equal(t, preparation.Bootstrap.Digest, fresh.Target.Bootstrap.Digest, "修改计划不能篡改运行时引导依据")
		intent, err := shard.ReplaceMember(vivid.CoordinationMemberReplacement{OldID: 1, LearnerID: 4}).Result()
		require.NoError(t, err)
		intents[id] = intent
		plan, err = shard.PlanMigration(1, 4)
		require.NoError(t, err)
		require.Equal(t, "start_and_admit_target", plan.NextAction)
		require.Equal(t, intent.Revision, plan.ExpectedRevision)
		// 查询计划不会接纳目标，也不会因观察而写入日志。
		before, err := shard.Observe(time.Second).Result()
		require.NoError(t, err)
		_, err = shard.PlanMigration(1, 4)
		require.NoError(t, err)
		after, err := shard.Observe(time.Second).Result()
		require.NoError(t, err)
		require.Equal(t, before.LastIndex, after.LastIndex)
	}
	// 进程中断不丢失替换意图；重启后计划从持久化配置恢复，不重新提交意图。
	require.NoError(t, source.Stop(5*time.Second))
	sourceOptions.Create = false
	source, admin = start(sourceOptions)
	for id := range uint32(2) {
		shard, _ := admin.Shard(id)
		require.Eventually(t, func() bool {
			plan, err := shard.PlanMigration(1, 4)
			return err == nil && plan.NextAction == "start_and_admit_target" && plan.ExpectedRevision == intents[id].Revision
		}, 5*time.Second, 10*time.Millisecond)
	}
	joining := declaration
	joining.NodeID, joining.Path, joining.Create, joining.Bootstraps = 4, filepath.Join(t.TempDir(), "target"), true, prepared
	_, targetAdmin := start(joining)
	for id := range uint32(2) {
		shard, _ := admin.Shard(id)
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := shard.Check(ctx)
			return err == nil
		}, 5*time.Second, 10*time.Millisecond)
		_, err := shard.AddNode(4, 5*time.Second).Result()
		require.NoError(t, err)
		targetShard, _ := targetAdmin.Shard(id)
		require.Eventually(t, func() bool {
			plan, err := targetShard.PlanMigration(1, 4)
			return err == nil && plan.NextAction == "completed" && plan.ExpectedRevision == intents[id].Revision
		}, 8*time.Second, 20*time.Millisecond)
	}
	require.NoError(t, admin.DrainVirtualActors(time.Second))
	require.Eventually(t, func() bool {
		report, err = admin.Retirement(context.Background())
		return err == nil && report.ReadyToStop
	}, 5*time.Second, 20*time.Millisecond)
	require.True(t, report.VirtualActors.Finished)
	for _, group := range report.Groups {
		require.True(t, group.Known)
		require.True(t, group.Removed)
		require.Empty(t, group.Blockers)
	}
}
