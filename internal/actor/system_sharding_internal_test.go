package actor

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestClusterSharding_TCPRegionalAdmissionMigrationAndRestart(t *testing.T) {
	addresses := map[uint64]string{1: admissionSystemAddress(t), 4: admissionSystemAddress(t), 5: admissionSystemAddress(t)}
	declaration := vivid.ClusterShardingOptions{
		Shards:      []vivid.ClusterShardOptions{{Voters: []uint64{1}, PrimaryDataCenter: "east", MinDataCenters: 1}},
		DataCenters: map[uint64]string{1: "east", 4: "east", 5: "west"},
	}
	start := func(local vivid.ClusterShardingOptions) (*System, *ClusterManagement) {
		s := NewSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()), vivid.WithActorSystemRemoting(addresses[local.NodeID]),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("regional-admission"),
				vivid.WithActorSystemClusterBootstrap(true), vivid.WithActorSystemClusterLaunchDelay(0),
				vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: addresses[1]}),
				vivid.WithActorSystemClusterDataCenter(declaration.DataCenters[local.NodeID]),
				vivid.WithActorSystemClusterSharding(local)))
		require.NoError(t, s.Start())
		t.Cleanup(func() {
			if !s.requestsStopped() {
				require.NoError(t, s.Stop(5*time.Second))
			}
		})
		admin, err := NewClusterManagement(s)
		require.NoError(t, err)
		shard, err := admin.Shard(0)
		require.NoError(t, err)
		return s, shard
	}
	local := declaration
	local.NodeID, local.Path, local.Create = 1, filepath.Join(t.TempDir(), "source"), true
	source, admin := start(local)
	require.Eventually(t, func() bool {
		status, err := admin.Status(time.Second).Result()
		return err == nil && status.Role == vivid.CoordinationLeader && status.RegistrationRevision != 0
	}, 5*time.Second, 10*time.Millisecond)
	revision, err := source.Cluster().Store("rooms").Create(context.Background(), "one", []byte("before migration"))
	require.NoError(t, err)
	var east *System
	var eastAdmin *ClusterManagement
	var eastOptions vivid.ClusterShardingOptions
	for _, id := range []uint64{4, 5} {
		prepared, err := admin.PrepareNode(clusterstore.CoordinationLearnerRequest{ID: id, Address: addresses[id]}).Result()
		require.NoError(t, err)
		joining := declaration
		joining.NodeID, joining.Path, joining.Create = id, filepath.Join(t.TempDir(), "joining"), true
		joining.Bootstraps = map[uint32]*vivid.CoordinationBootstrap{0: prepared.Bootstrap}
		system, management := start(joining)
		_, err = admin.AddNode(id, 5*time.Second).Result()
		require.NoError(t, err)
		if id == 4 {
			east, eastAdmin, eastOptions = system, management, joining
		}
	}
	configuration, err := admin.Configuration(time.Second).Result()
	require.NoError(t, err)
	_, err = admin.ChangeMembers(vivid.CoordinationConfigurationChange{ExpectedVersion: configuration.Stable.Version, Voters: []uint64{5}, Learners: []uint64{1, 4}}).Result()
	require.Error(t, err, "西区不能取得声明为东区多数派的分片投票权")
	after, err := admin.Configuration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, configuration.Stable.Version, after.Stable.Version)
	// 明确的未追平拒绝尚未提案，可等待复制进度后重试；未知结果不得重发。
	require.Eventually(t, func() bool {
		_, err := admin.ChangeMembers(vivid.CoordinationConfigurationChange{ExpectedVersion: after.Stable.Version, Voters: []uint64{4}, Learners: []uint64{1, 5}}).Result()
		if errors.Is(err, vivid.ErrorCoordinationLearnerNotReady) {
			return false
		}
		require.NoError(t, err, "合法地域内可转移独立分片的投票副本")
		return true
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, source.Stop(5*time.Second))
	require.Eventually(t, func() bool {
		status, err := eastAdmin.Status(time.Second).Result()
		return err == nil && status.Role == vivid.CoordinationLeader
	}, 5*time.Second, 10*time.Millisecond)
	record, err := east.Cluster().Store("rooms").Get(context.Background(), "one")
	require.NoError(t, err)
	require.Equal(t, revision, record.Revision)
	require.Equal(t, "before migration", string(record.Value))
	require.NoError(t, east.Stop(5*time.Second))
	eastOptions.Create = false
	east, eastAdmin = start(eastOptions)
	require.Eventually(t, func() bool {
		status, err := eastAdmin.Status(time.Second).Result()
		return err == nil && status.Role == vivid.CoordinationLeader
	}, 5*time.Second, 10*time.Millisecond)
	record, err = east.Cluster().Store("rooms").Get(context.Background(), "one")
	require.NoError(t, err)
	require.Equal(t, revision, record.Revision)
}
