package clusteradmin_test

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/clusteradmin"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func nodeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

func TestClient_NodeLifecycle(t *testing.T) {
	address, targetAddress := nodeAddress(t), nodeAddress(t)
	members := map[uint64]string{1: address}
	newNode := func(id uint64, address string, credential *vivid.CoordinationBootstrap) vivid.PrimaryActorSystem {
		system := bootstrap.NewActorSystem(
			vivid.WithActorSystemRemoting(address),
			vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))),
			vivid.WithActorSystemClusterOptions(
				vivid.WithActorSystemClusterName("admin-test"),
				vivid.WithActorSystemClusterBootstrap(true),
				vivid.WithActorSystemClusterLaunchDelay(0),
				vivid.WithActorSystemClusterGossipInterval(20*time.Millisecond),
				vivid.WithActorSystemClusterGracefulShutdownTimeout(50*time.Millisecond),
				vivid.WithActorSystemClusterCoordinationMembers(members),
				vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{
					NodeID: id, Path: filepath.Join(t.TempDir(), "node.wal"), Create: true, Bootstrap: credential,
					HeartbeatInterval: 20 * time.Millisecond, ElectionMin: 80 * time.Millisecond, ElectionMax: 160 * time.Millisecond,
				}),
			),
		)
		t.Cleanup(func() { require.NoError(t, system.Stop(3*time.Second)) })
		return system
	}
	source := newNode(1, address, nil)
	admin, err := clusteradmin.New(source)
	require.NoError(t, err)
	_, err = admin.Status().Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, source.Start())
	require.NoError(t, admin.Ready(time.Second).Wait())
	require.Eventually(t, func() bool {
		status, statusErr := admin.Status(time.Second).Result()
		return statusErr == nil && status.Role == vivid.CoordinationLeader && status.RegistrationRevision != 0
	}, 3*time.Second, 10*time.Millisecond)
	_, err = admin.AddNode(0).Result()
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	_, err = admin.AddNode(2, -time.Second).Result()
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	prepared, err := admin.PrepareNode(clusteradmin.NodeRequest{ID: 2, Address: targetAddress}).Result()
	require.NoError(t, err)
	require.Equal(t, clusteradmin.NodeReserved, prepared.Phase)
	require.NotNil(t, prepared.Bootstrap)
	_, err = admin.AddNode(2, 40*time.Millisecond).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationTimeout)
	require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown, "目标未确认时尚未提出接纳")
	unchanged, err := admin.Node(2).Result()
	require.NoError(t, err)
	require.Equal(t, clusteradmin.NodeReserved, unchanged.Phase)
	target := newNode(2, targetAddress, prepared.Bootstrap)
	require.NoError(t, target.Start())
	// 调用方只提供节点编号，预留和配置版本在框架的串行边界核对。
	result, err := admin.AddNode(2).Result()
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Version)
	observed, err := admin.Node(2).Result()
	require.NoError(t, err)
	require.Equal(t, clusteradmin.NodeAdmitted, observed.Phase)
	require.Nil(t, observed.Bootstrap)
	configuration, err := admin.Configuration().Result()
	require.NoError(t, err)
	require.Equal(t, []uint64{2}, configuration.Stable.Learners)
	_, err = admin.AddNode(2).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationConflict, "不会重复接纳已加入节点")
}

func TestClient_InvalidAndDisabled(t *testing.T) {
	_, err := clusteradmin.New(nil)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	system := bootstrap.NewActorSystem()
	admin, err := clusteradmin.New(system)
	require.NoError(t, err)
	require.NoError(t, system.Start())
	t.Cleanup(func() { require.NoError(t, system.Stop(time.Second)) })
	_, err = admin.AddNode(2).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
	_, err = admin.LookupOwnership("worker", "one").Result()
	require.ErrorIs(t, err, vivid.ErrorVirtualRouteUnavailable)
}

func TestClient_LocalVirtualActorDrain(t *testing.T) {
	system := bootstrap.NewActorSystem(vivid.WithActorSystemVirtualActor(vivid.NewVirtualActorKind[string]("worker"), func(string) (vivid.Actor, error) {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			if value, ok := ctx.Message().(string); ok {
				ctx.Reply(value)
			}
		}), nil
	}))
	admin, err := clusteradmin.New(system)
	require.NoError(t, err)
	require.NoError(t, system.Start())
	t.Cleanup(func() { require.NoError(t, system.Stop(time.Second)) })
	ref, err := vivid.NewVirtualActorKind[string]("worker").Ref("one")
	require.NoError(t, err)
	value, err := system.Ask(ref, "value", time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, "value", value, "单进程虚拟 Actor 使用类型化逻辑引用")
	require.NoError(t, admin.DrainVirtualActors(time.Second))
	require.NoError(t, admin.DrainVirtualActors(time.Second), "重复排空等待同一次结果")
	require.Error(t, system.Ask(ref, "late", time.Second).Wait(), "排空后不重新激活")
}
