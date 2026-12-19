package actor

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestVirtualEnvironment_ReferenceFollowsSendingSystem(t *testing.T) {
	kind := vivid.NewVirtualActorKind[string]("environment-worker")
	ref, err := kind.Ref("one")
	require.NoError(t, err)
	host := func(label string) vivid.ActorSystemOption {
		return vivid.WithActorSystemVirtualActor(kind, func(string) (vivid.ActorFN, error) {
			return func(ctx vivid.ActorContext) {
				switch ctx.Message().(type) {
				case int:
					ctx.Reply(label)
				case vivid.ActorRef:
					ctx.Reply(ctx.Ref())
				}
			}, nil
		})
	}
	// 引用在系统创建前取得；两个本地系统拥有各自的同名实例。
	first := NewTestSystem(t, host("local-first"))
	second := NewTestSystem(t, host("local-second"))
	t.Cleanup(func() { require.NoError(t, first.Stop(time.Second)); require.NoError(t, second.Stop(time.Second)) })
	for system, label := range map[vivid.ActorSystem]string{first: "local-first", second: "local-second"} {
		value, err := system.Ask(ref, 1).Result()
		require.NoError(t, err)
		require.Equal(t, label, value)
	}

	address := admissionSystemAddress(t)
	options := coordinationTestOptions(filepath.Join(t.TempDir(), "owner.wal"), address)
	// 不传任何虚拟路由配置：托管节点和纯调用节点自然使用集群作用域。
	owner := publicVirtualSystem(t, address, testCoordinationOption(options), host("cluster-owner"))
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), vivid.WithActorSystemClusterOptions(
		vivid.WithActorSystemClusterName(options.GroupID),
		vivid.WithActorSystemClusterCoordinationMembers(options.Members),
		vivid.WithActorSystemClusterLaunchDelay(0),
	))
	waitVirtualControlReady(t, owner, caller)
	for _, system := range []*System{owner, caller} {
		value, err := system.Ask(ref, caller.Ref(), 3*time.Second).Result()
		require.NoError(t, err)
		require.Equal(t, address, value.(vivid.ActorRef).GetAddress())
	}
	require.Empty(t, caller.options.VirtualActors)
	require.Empty(t, caller.virtualCoordinator.entries, "纯调用方不创建本地实例")
	stream, err := caller.VirtualCalls(ref)
	require.NoError(t, err)
	defer stream.Close()
	value, err := stream.Call(t.Context(), caller.Ref()).Result()
	require.NoError(t, err)
	require.Equal(t, address, value.(vivid.ActorRef).GetAddress())
}

func TestVirtualEnvironment_MissingCoordinationDoesNotActivateLocally(t *testing.T) {
	kind := vivid.NewVirtualActorKind[string]("worker")
	ref, err := kind.Ref("one")
	require.NoError(t, err)
	cluster := vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("gossip-only"), vivid.WithActorSystemClusterLaunchDelay(0))
	var created atomic.Int32
	factory := vivid.WithActorSystemVirtualActor(kind, func(string) (vivid.ActorFN, error) {
		created.Add(1)
		return func(vivid.ActorContext) {}, nil
	})
	host := NewSystem(vivid.WithActorSystemRemoting(admissionSystemAddress(t)), cluster, factory)
	require.ErrorIs(t, host.Start(), vivid.ErrorCoordinationNotEnabled, "托管配置在启动时拒绝缺失协调成员")
	require.Zero(t, created.Load())

	// 普通 Gossip 节点仍能启动；调用虚拟身份时明确拒绝，不降级本地。
	caller := publicVirtualSystem(t, admissionSystemAddress(t), cluster)
	require.Nil(t, caller.virtualCoordinator.cluster, "仅成员发现不分配虚拟路由客户端")
	require.Nil(t, caller.virtualCoordinator.gate)
	require.ErrorIs(t, caller.Ask(ref, 1, time.Second).Wait(), vivid.ErrorCoordinationNotEnabled)
	require.Empty(t, caller.virtualCoordinator.entries)
}

func TestVirtualEnvironment_UnavailableCoordinationDoesNotActivateLocally(t *testing.T) {
	kind := vivid.NewVirtualActorKind[string]("worker")
	ref, err := kind.Ref("one")
	require.NoError(t, err)
	var created atomic.Int32
	// 保留集群配置但不存在协调副本，不能以本节点代替集群归属。
	system := publicVirtualSystem(t, admissionSystemAddress(t),
		vivid.WithActorSystemClusterOptions(
			vivid.WithActorSystemClusterName("unavailable-coordination"),
			vivid.WithActorSystemClusterBootstrap(true),
			vivid.WithActorSystemClusterLaunchDelay(0),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: admissionSystemAddress(t)}),
			vivid.WithActorSystemClusterVirtualActorRouting(vivid.VirtualActorRoutingOptions{Timeout: 150 * time.Millisecond}),
		),
		vivid.WithActorSystemVirtualActor(kind, func(string) (vivid.ActorFN, error) {
			created.Add(1)
			return func(ctx vivid.ActorContext) { ctx.Reply("unexpected local activation") }, nil
		}),
	)
	require.Error(t, system.Ask(ref, 1, time.Second).Wait())
	require.Zero(t, created.Load())
	require.Empty(t, system.virtualCoordinator.entries)
}
