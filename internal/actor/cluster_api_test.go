package actor

import (
	"reflect"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestSystem_ClusterFacade(t *testing.T) {
	system := NewSystem()
	cluster := system.Cluster()
	require.Same(t, cluster, system.Cluster(), "入口绑定系统，不按次创建代理或独立生命周期")
	require.Equal(t, 3, reflect.TypeOf(cluster).NumMethod(), "业务集群入口不携带部署或危险维护能力")
	for _, method := range []string{"VirtualRef", "ClusterReady", "ClusterSnapshot", "CoordinationStatus", "PrepareCoordinationLearner", "AdmitCoordinationLearner", "ChangeCoordinationConfiguration", "RevokeVirtualActorOwnership", "DrainVirtualActors"} {
		_, exists := reflect.TypeOf(system).MethodByName(method)
		require.False(t, exists, "不能通过具体系统重新暴露管理入口: %s", method)
	}
	require.ErrorIs(t, cluster.Ready().Wait(), vivid.ErrorActorSystemNotStarted)
	require.NoError(t, system.Start())
	require.ErrorIs(t, cluster.Ready().Wait(), vivid.ErrorClusterNotEnabled)
	require.ErrorIs(t, cluster.Snapshot().Wait(), vivid.ErrorClusterNotEnabled)
	require.True(t, cluster.VirtualRef("worker", "one").IsVirtual())
	require.NoError(t, system.Stop(time.Second))
	require.ErrorIs(t, cluster.Snapshot().Wait(), vivid.ErrorActorSystemStopped)
}

//go:noinline
func clusterForBenchmark(system vivid.ActorSystem) vivid.Cluster { return system.Cluster() }

func BenchmarkSystem_Cluster(b *testing.B) {
	system := NewSystem()
	b.ReportAllocs()
	for b.Loop() {
		if clusterForBenchmark(system) == nil {
			b.Fatal("missing cluster")
		}
	}
}
