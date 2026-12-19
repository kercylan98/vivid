package clusteradmin

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/stretchr/testify/require"
)

func TestClusterBackup_PublicOptionsAndRecovery(t *testing.T) {
	source := vivid.NewActorSystemClusterOptions(
		vivid.WithActorSystemClusterName("source"),
		vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "127.0.0.1:9101"}),
		vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 1, Path: filepath.Join(t.TempDir(), "source.wal")}),
	)
	config, err := clusterBackupConfig(source, false)
	require.NoError(t, err)
	storage, err := clusterstore.CreateRaftStorage(source.Coordination.Path, config)
	require.NoError(t, err)
	require.NoError(t, storage.Close())
	backup := filepath.Join(t.TempDir(), "business.backup")
	require.NoError(t, ExportBackup(backup, source))
	target := vivid.NewActorSystemClusterOptions(
		vivid.WithActorSystemClusterName("recovered"),
		vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{10: "127.0.0.1:9201"}),
		vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 10, Path: filepath.Join(t.TempDir(), "restored.wal")}),
	)
	require.NoError(t, RestoreBackup(backup, target))
	require.False(t, target.Coordination.Create)
	config, err = clusterBackupConfig(target, false)
	require.NoError(t, err)
	storage, err = clusterstore.OpenRaftStorage(target.Coordination.Path, config)
	require.NoError(t, err)
	hard, err := storage.State()
	require.NoError(t, err)
	require.EqualValues(t, 1, hard.Commit)
	require.NoError(t, storage.Close())
	require.ErrorIs(t, RestoreBackup(backup, target), os.ErrExist)
	require.Error(t, ExportBackup(backup, nil))
	require.Error(t, RestoreBackup(backup, vivid.NewActorSystemClusterOptions()))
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
func TestClusterBackup_PublicStartRestoresBusiness(t *testing.T) {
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
		)
	}
	start := func(options *vivid.ActorSystemClusterOptions) vivid.PrimaryActorSystem {
		system := bootstrap.NewActorSystem(vivid.WithActorSystemRemoting(options.CoordinationMembers[1]),
			vivid.WithActorSystemClusterOptions(func(destination *vivid.ActorSystemClusterOptions) { *destination = *options }),
			vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[string]("worker"), func(string) (vivid.Actor, error) { return new(backupStateWorker), nil }))
		require.NoError(t, system.Start())
		t.Cleanup(func() {
			err := system.Stop(5 * time.Second)
			if !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
				require.NoError(t, err)
			}
		})
		require.Eventually(t, func() bool {
			admin, adminErr := New(system)
			require.NoError(t, adminErr)
			status, err := admin.Status(time.Second).Result()
			return err == nil && status.Role == vivid.CoordinationLeader && status.RegistrationRevision != 0
		}, 5*time.Second, 10*time.Millisecond)
		return system
	}
	source := options("business-source", true)
	system := start(source)
	value, err := system.Ask(virtualRefForTest("worker", "one"), "saved-value", 5*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "saved-value", value)
	store := system.Cluster().Store("rooms")
	_, err = store.Create(context.Background(), "one", []byte("saved-kv"))
	require.NoError(t, err)
	_, err = system.Cluster().Store("other").Create(context.Background(), "one", nil)
	require.NoError(t, err)
	before, err := store.Get(context.Background(), "one")
	require.NoError(t, err)
	require.NoError(t, system.Stop(5*time.Second))
	backup := filepath.Join(t.TempDir(), "business.backup")
	require.NoError(t, ExportBackup(backup, source))
	target := options("business-recovered", false)
	require.NoError(t, RestoreBackup(backup, target))
	restored := start(target)
	value, err = restored.Ask(virtualRefForTest("worker", "one"), "read", 5*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "saved-value", value)
	record, err := restored.Cluster().Store("rooms").Get(context.Background(), "one")
	require.NoError(t, err)
	require.Equal(t, "saved-kv", string(record.Value))
	require.EqualValues(t, 1, record.Revision.Index, "新组重置业务版本，必须重新读取")
	_, err = restored.Cluster().Store("rooms").CompareAndSwap(context.Background(), "one", before.Revision, []byte("stale"))
	require.ErrorIs(t, err, vivid.ErrorClusterStoreConflict)
	updated, err := restored.Cluster().Store("rooms").CompareAndSwap(context.Background(), "one", record.Revision, []byte("new-kv"))
	require.NoError(t, err)
	empty, err := restored.Cluster().Store("other").Get(context.Background(), "one")
	require.NoError(t, err)
	require.True(t, empty.Exists)
	require.Empty(t, empty.Value)
	value, err = restored.Ask(virtualRefForTest("worker", "one"), "new-value", 5*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "new-value", value)
	require.NoError(t, restored.Stop(5*time.Second))
	restarted := start(target)
	record, err = restarted.Cluster().Store("rooms").Get(context.Background(), "one")
	require.NoError(t, err)
	require.Equal(t, "new-kv", string(record.Value))
	require.Equal(t, updated, record.Revision)
	value, err = restarted.Ask(virtualRefForTest("worker", "one"), "read", 5*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "new-value", value)
}

func TestClusterBackup_KVOnlyPublicRecovery(t *testing.T) {
	options := func(group string, create bool) *vivid.ActorSystemClusterOptions {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		return vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName(group),
			vivid.WithActorSystemClusterBootstrap(true), vivid.WithActorSystemClusterLaunchDelay(0),
			vivid.WithActorSystemClusterGossipInterval(20*time.Millisecond),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: address}),
			vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 1, Path: filepath.Join(t.TempDir(), "node.wal"), Create: create,
				HeartbeatInterval: 10 * time.Millisecond, ElectionMin: 60 * time.Millisecond, ElectionMax: 100 * time.Millisecond}))
	}
	start := func(o *vivid.ActorSystemClusterOptions) vivid.PrimaryActorSystem {
		s := bootstrap.NewActorSystem(vivid.WithActorSystemRemoting(o.CoordinationMembers[1]),
			vivid.WithActorSystemClusterOptions(func(target *vivid.ActorSystemClusterOptions) { *target = *o }))
		require.NoError(t, s.Start())
		t.Cleanup(func() {
			if err := s.Stop(5 * time.Second); !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
				require.NoError(t, err)
			}
		})
		admin, err := New(s)
		require.NoError(t, err)
		require.NoError(t, admin.Ready(5*time.Second).Wait())
		// 备份验证从成员登记与多数派读取就绪后开始，不把首次启动的后台落盘混入业务写入。
		require.Eventually(t, func() bool {
			status, err := admin.Status(time.Second).Result()
			if err != nil || status.Role != vivid.CoordinationLeader || status.RegistrationRevision == 0 {
				return false
			}
			_, err = s.Cluster().Store("app").Get(context.Background(), "one")
			return err == nil
		}, 5*time.Second, 10*time.Millisecond)
		return s
	}
	source := options("kv-backup-source", true)
	s := start(source)
	_, err := s.Cluster().Store("app").Create(context.Background(), "one", []byte("kv-only"))
	require.NoError(t, err)
	require.NoError(t, s.Stop(5*time.Second))
	backup := filepath.Join(t.TempDir(), "cluster.backup")
	require.NoError(t, ExportBackup(backup, source))
	target := options("kv-backup-target", false)
	require.NoError(t, RestoreBackup(backup, target))
	restored := start(target)
	record, err := restored.Cluster().Store("app").Get(context.Background(), "one")
	require.NoError(t, err)
	require.True(t, record.Exists)
	require.Equal(t, "kv-only", string(record.Value))
	require.NoError(t, restored.Cluster().Store("app").Delete(context.Background(), "one", record.Revision))
}

func virtualRefForTest(kind, name string) vivid.ActorRef {
	ref, err := vivid.NewVirtualActorKind[string](kind).Ref(name)
	if err != nil {
		panic(err)
	}
	return ref
}
