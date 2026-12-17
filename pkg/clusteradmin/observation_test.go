package clusteradmin_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/clusteradmin"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestShardObservation_PublicRoutingIsolationAndLifecycle(t *testing.T) {
	address := nodeAddress(t)
	system := bootstrap.NewActorSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()),
		vivid.WithActorSystemRemoting(address),
		vivid.WithActorSystemClusterOptions(
			vivid.WithActorSystemClusterName("observe-shards"),
			vivid.WithActorSystemClusterBootstrap(true),
			vivid.WithActorSystemClusterLaunchDelay(0),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: address}),
			vivid.WithActorSystemClusterSharding(vivid.ClusterShardingOptions{
				Shards: []vivid.ClusterShardOptions{{Voters: []uint64{1}}, {Voters: []uint64{1}}},
				NodeID: 1, Path: filepath.Join(t.TempDir(), "shards"), Create: true,
			})))
	admin, err := clusteradmin.New(system)
	require.NoError(t, err)
	shard, err := admin.Shard(1)
	require.NoError(t, err)
	_, err = shard.Check(context.Background())
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, system.Start())
	t.Cleanup(func() { _ = system.Stop(5 * time.Second) })

	directory, err := admin.Shards()
	require.NoError(t, err)
	require.Len(t, directory, 2)
	require.NotEqual(t, directory[0].Group, directory[1].Group)
	directory[0].InitialReplicas[0].ID = 99
	fresh, err := admin.Shards()
	require.NoError(t, err)
	require.EqualValues(t, 1, fresh[0].InitialReplicas[0].ID)
	_, err = admin.LocateActor("", "one")
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	_, err = admin.LocateStore("", "one")
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	actorShard, err := admin.LocateActor("rooms", "one")
	require.NoError(t, err)
	require.Equal(t, fresh[actorShard.ID].Group, actorShard.Group)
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

	// 使用实际业务版本校验定位，避免诊断入口与路由各自形成一套映射。
	for i := range 8 {
		key := fmt.Sprintf("key-%d", i)
		located, err := admin.LocateStore("rooms", key)
		require.NoError(t, err)
		revision, err := system.Cluster().Store("rooms").Create(context.Background(), key, []byte(key))
		require.NoError(t, err)
		require.Equal(t, located.Group, hex.EncodeToString(revision.Group[:]))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	checked, err := shard.Check(ctx)
	require.NoError(t, err)
	require.Equal(t, "available", checked.State)
	require.Equal(t, fresh[1].Group, checked.Group)
	observed, err := shard.Observe(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, checked.Group, observed.Group)
	require.Positive(t, observed.Requests.Read.Completed)
	// 未选择分片的诊断不得偷偷使用零号数据片；本夹具没有托管控制组。
	_, err = admin.Observe(time.Second).Result()
	require.Error(t, err)
	canceled, stop := context.WithCancel(context.Background())
	stop()
	checked, err = shard.Check(canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, "unknown", checked.State)
	require.NoError(t, system.Stop(5*time.Second))
	_, err = shard.Check(context.Background())
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
}
