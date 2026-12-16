package bootstrap

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/clusteradmin"
	"github.com/stretchr/testify/require"
)

func TestVirtualActorBackup_PublicOptionsAndRecovery(t *testing.T) {
	source := vivid.NewActorSystemClusterOptions(
		vivid.WithActorSystemClusterName("source"),
		vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "127.0.0.1:9101"}),
		vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 1, Path: filepath.Join(t.TempDir(), "source.wal")}),
	)
	config, err := virtualBackupConfig(source, false)
	require.NoError(t, err)
	storage, err := clusterstore.CreateRaftStorage(source.Coordination.Path, config)
	require.NoError(t, err)
	require.NoError(t, storage.Close())
	backup := filepath.Join(t.TempDir(), "business.backup")
	require.NoError(t, ExportVirtualActorBackup(backup, source))
	target := vivid.NewActorSystemClusterOptions(
		vivid.WithActorSystemClusterName("recovered"),
		vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{10: "127.0.0.1:9201"}),
		vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 10, Path: filepath.Join(t.TempDir(), "restored.wal")}),
	)
	require.NoError(t, RestoreVirtualActorBackup(backup, target))
	require.False(t, target.Coordination.Create)
	config, err = virtualBackupConfig(target, false)
	require.NoError(t, err)
	storage, err = clusterstore.OpenRaftStorage(target.Coordination.Path, config)
	require.NoError(t, err)
	hard, err := storage.State()
	require.NoError(t, err)
	require.EqualValues(t, 1, hard.Commit)
	require.NoError(t, storage.Close())
	require.ErrorIs(t, RestoreVirtualActorBackup(backup, target), os.ErrExist)
	require.Error(t, ExportVirtualActorBackup(backup, nil))
	require.Error(t, RestoreVirtualActorBackup(backup, vivid.NewActorSystemClusterOptions()))
}

type backupStateWorker struct {
	data []byte
	save vivid.VirtualStateSaver
}

func (w *backupStateWorker) OnRestoreVirtualState(data []byte, save vivid.VirtualStateSaver) error {
	w.data, w.save = data, save
	return nil
}

func (w *backupStateWorker) OnReceive(ctx vivid.ActorContext) {
	if value, ok := ctx.Message().(string); ok {
		if value != "read" {
			if err := w.save([]byte(value)); err != nil {
				ctx.Reply(err)
				return
			}
			w.data = []byte(value)
		}
		ctx.Reply(string(w.data))
	}
}

// 只经公开配置、Actor 与备份入口完成真实持久化灾备，再启动新组恢复业务。
func TestVirtualActorBackup_PublicStartRestoresBusiness(t *testing.T) {
	options := func(group string, create bool) *vivid.ActorSystemClusterOptions {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		return vivid.NewActorSystemClusterOptions(
			vivid.WithActorSystemClusterName(group),
			vivid.WithActorSystemClusterBootstrap(true),
			vivid.WithActorSystemClusterLaunchDelay(0),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: address}),
			vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 1, Path: filepath.Join(t.TempDir(), "node.wal"), Create: create,
				HeartbeatInterval: 10 * time.Millisecond, ElectionMin: 60 * time.Millisecond, ElectionMax: 100 * time.Millisecond}),
			vivid.WithActorSystemClusterVirtualActors(vivid.VirtualActorRoutingOptions{}),
		)
	}
	start := func(options *vivid.ActorSystemClusterOptions) vivid.PrimaryActorSystem {
		system := NewActorSystem(vivid.WithActorSystemRemoting(options.CoordinationMembers[1]),
			vivid.WithActorSystemClusterOptions(func(destination *vivid.ActorSystemClusterOptions) { *destination = *options }),
			vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return new(backupStateWorker) })))
		require.NoError(t, system.Start())
		t.Cleanup(func() {
			err := system.Stop(5 * time.Second)
			if !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
				require.NoError(t, err)
			}
		})
		require.Eventually(t, func() bool {
			admin, adminErr := clusteradmin.New(system)
			require.NoError(t, adminErr)
			status, err := admin.Status(time.Second).Result()
			return err == nil && status.Role == vivid.CoordinationLeader && status.RegistrationRevision != 0
		}, 5*time.Second, 10*time.Millisecond)
		return system
	}
	source := options("business-source", true)
	system := start(source)
	value, err := system.Ask(system.Cluster().VirtualRef("worker", "one"), "saved-value", 5*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "saved-value", value)
	require.NoError(t, system.Stop(5*time.Second))
	backup := filepath.Join(t.TempDir(), "business.backup")
	require.NoError(t, ExportVirtualActorBackup(backup, source))
	target := options("business-recovered", false)
	require.NoError(t, RestoreVirtualActorBackup(backup, target))
	restored := start(target)
	value, err = restored.Ask(restored.Cluster().VirtualRef("worker", "one"), "read", 5*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "saved-value", value)
	value, err = restored.Ask(restored.Cluster().VirtualRef("worker", "one"), "new-value", 5*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "new-value", value)
}
