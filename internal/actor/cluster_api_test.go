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
	methods := make([]string, reflect.TypeOf(cluster).NumMethod())
	for i := range methods {
		methods[i] = reflect.TypeOf(cluster).Method(i).Name
	}
	require.ElementsMatch(t, []string{"VirtualRef", "VirtualCalls", "Store", "Topic"}, methods,
		"业务集群入口仅提供逻辑引用、顺序调用流、业务存储和 Topic")
	for _, method := range []string{"VirtualRef", "ClusterReady", "ClusterSnapshot", "CoordinationStatus", "PrepareCoordinationLearner", "AdmitCoordinationLearner", "ChangeCoordinationConfiguration", "RevokeVirtualActorOwnership", "DrainVirtualActors"} {
		_, exists := reflect.TypeOf(system).MethodByName(method)
		require.False(t, exists, "不能通过具体系统重新暴露管理入口: %s", method)
	}
	require.NoError(t, system.Start())
	require.True(t, cluster.VirtualRef("worker", "one").IsVirtual())
	require.NoError(t, system.Stop(time.Second))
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
