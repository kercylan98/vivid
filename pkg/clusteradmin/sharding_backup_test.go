package clusteradmin

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestShardedBackup_PublicBundleRecoveryAndValidation(t *testing.T) {
	options := func(name string, create bool) *vivid.ActorSystemClusterOptions {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		return vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName(name),
			vivid.WithActorSystemClusterBootstrap(true), vivid.WithActorSystemClusterLaunchDelay(0),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: address}),
			vivid.WithActorSystemClusterSharding(vivid.ClusterShardingOptions{
				Shards: []vivid.ClusterShardOptions{{Voters: []uint64{1}}, {Voters: []uint64{1}}},
				NodeID: 1, Path: filepath.Join(t.TempDir(), "shards"), Create: create,
			}))
	}
	start := func(o *vivid.ActorSystemClusterOptions) vivid.PrimaryActorSystem {
		system := bootstrap.NewActorSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()),
			vivid.WithActorSystemRemoting(o.CoordinationMembers[1]),
			vivid.WithActorSystemClusterOptions(func(target *vivid.ActorSystemClusterOptions) { *target = *o }))
		require.NoError(t, system.Start())
		t.Cleanup(func() {
			err := system.Stop(5 * time.Second)
			if !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
				require.NoError(t, err)
			}
		})
		admin, err := New(system)
		require.NoError(t, err)
		for id := uint32(0); id < 2; id++ {
			shard, err := admin.Shard(id)
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				status, err := shard.Status(time.Second).Result()
				return err == nil && status.Role == vivid.CoordinationLeader && status.RegistrationRevision != 0
			}, 5*time.Second, 10*time.Millisecond)
		}
		return system
	}
	source := options("bundle-source", true)
	system := start(source)
	previous := make(map[string]vivid.ClusterStoreRevision)
	groups := make(map[[32]byte]bool)
	for id := range 16 {
		key := fmt.Sprintf("room-%d", id)
		revision, err := system.Cluster().Store("rooms").Create(context.Background(), key, []byte(key))
		require.NoError(t, err)
		previous[key], groups[revision.Group] = revision, true
	}
	require.Len(t, groups, 2, "实际业务必须覆盖全部分片")
	require.NoError(t, system.Stop(5*time.Second))
	backup := filepath.Join(t.TempDir(), "cluster.zip")
	require.Error(t, ExportBackup(backup, source), "分片集群不得静默导出控制组")
	require.Error(t, ExportShardedBackup(backup, map[uint32]*vivid.ActorSystemClusterOptions{0: source}))
	require.NoError(t, ExportShardedBackup(backup, map[uint32]*vivid.ActorSystemClusterOptions{0: source, 1: source}))
	require.ErrorIs(t, ExportShardedBackup(backup, map[uint32]*vivid.ActorSystemClusterOptions{0: source, 1: source}), os.ErrExist)
	// 后片损坏须在发布任何目标 WAL 之前发现。
	tampered := filepath.Join(t.TempDir(), "tampered.zip")
	in, err := zip.OpenReader(backup)
	require.NoError(t, err)
	out, err := os.Create(tampered)
	require.NoError(t, err)
	writer := zip.NewWriter(out)
	for _, entry := range in.File {
		reader, err := entry.Open()
		require.NoError(t, err)
		data, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		if entry.Name == "shard-1.backup" {
			data[len(data)-1] ^= 1
		}
		destination, err := writer.Create(entry.Name)
		require.NoError(t, err)
		_, err = destination.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	require.NoError(t, out.Close())
	require.NoError(t, in.Close())
	bad := options("bundle-tampered", false)
	require.Error(t, RestoreShardedBackup(tampered, bad))
	_, err = os.Stat(shardWALPath(bad, 0))
	require.True(t, os.IsNotExist(err))
	small := options("bundle-small", false)
	small.Storage.ValueBytes = 1
	require.Error(t, RestoreShardedBackup(backup, small))
	_, err = os.Stat(shardWALPath(small, 0))
	require.True(t, os.IsNotExist(err))
	target := options("bundle-restored", false)
	require.NoError(t, RestoreShardedBackup(backup, target))
	require.ErrorIs(t, RestoreShardedBackup(backup, target), os.ErrExist)
	restored := start(target)
	for key, old := range previous {
		record, err := restored.Cluster().Store("rooms").Get(context.Background(), key)
		require.NoError(t, err)
		require.Equal(t, key, string(record.Value))
		require.NotEqual(t, old.Group, record.Revision.Group)
		_, err = restored.Cluster().Store("rooms").CompareAndSwap(context.Background(), key, old, nil)
		require.ErrorIs(t, err, vivid.ErrorClusterStoreConflict)
	}
}
