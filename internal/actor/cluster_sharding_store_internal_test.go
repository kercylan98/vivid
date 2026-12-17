package actor

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClusterSharding_StoreIsolationAndRevisionScope(t *testing.T) {
	addresses := map[uint64]string{1: admissionSystemAddress(t), 2: admissionSystemAddress(t), 3: admissionSystemAddress(t)}
	declaration := vivid.ClusterShardingOptions{
		Shards: []vivid.ClusterShardOptions{
			{Voters: []uint64{1}, PrimaryDataCenter: "east", MinDataCenters: 1},
			{Voters: []uint64{2}, PrimaryDataCenter: "west", MinDataCenters: 1},
		},
		DataCenters: map[uint64]string{1: "east", 2: "west", 3: "east"},
	}
	base := func(local vivid.ClusterShardingOptions) []vivid.ActorSystemOption {
		return []vivid.ActorSystemOption{
			vivid.WithActorSystemLogger(log.NewSilentLogger()),
			vivid.WithActorSystemClusterOptions(
				vivid.WithActorSystemClusterName("shard-store"),
				vivid.WithActorSystemClusterCoordinationMembers(addresses),
				vivid.WithActorSystemClusterSharding(local),
				vivid.WithActorSystemClusterLaunchDelay(0),
				vivid.WithActorSystemClusterGracefulShutdownTimeout(200*time.Millisecond),
				vivid.WithActorSystemClusterBootstrap(true),
			),
		}
	}
	first, second := declaration, declaration
	first.NodeID, first.Path, first.Create = 1, filepath.Join(t.TempDir(), "east"), true
	second.NodeID, second.Path, second.Create = 2, filepath.Join(t.TempDir(), "west"), true
	start := func(options vivid.ClusterShardingOptions) *System {
		system := NewSystem(append(base(options), vivid.WithActorSystemRemoting(addresses[options.NodeID]))...)
		require.NoError(t, system.Start())
		t.Cleanup(func() {
			if !system.requestsStopped() {
				require.NoError(t, system.Stop(3*time.Second))
			}
		})
		return system
	}
	east, west := start(first), start(second)
	caller := NewSystem(append(base(declaration), vivid.WithActorSystemRemoting(admissionSystemAddress(t)))...)
	require.NoError(t, caller.Start())
	t.Cleanup(func() { require.NoError(t, caller.Stop(3*time.Second)) })
	store := caller.Cluster().Store("rooms")
	keys := make([]string, 2)
	for candidate := 0; keys[0] == "" || keys[1] == ""; candidate++ {
		key := fmt.Sprintf("room-%d", candidate)
		keys[logicalShard(2, "store", "rooms", key)] = key
	}
	// 就绪探测只读，不重复可能已经提交的 Create。
	for id, key := range keys {
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := store.Get(ctx, key)
			if err == nil {
				return
			}
			// 失败时同时保留本地共识进度，区分尚未选主、后台刷盘及远程联络。
			host := east
			if id == 1 {
				host = west
			}
			ref, refErr := NewRef(host.Ref().GetAddress(), coordinationShardPath(uint32(id)))
			if !assert.NoError(collect, refErr) {
				return
			}
			status, statusErr := host.Ask(ref, clusterstore.RaftRuntimeStatusRequest{}, 100*time.Millisecond).Result()
			assert.NoError(collect, err, "分片 %d 读取失败；本地状态=%+v，状态查询错误=%v", id, status, statusErr)
		}, 5*time.Second, 10*time.Millisecond)
	}
	left, err := store.Create(context.Background(), keys[0], []byte("east"))
	require.NoError(t, err)
	right, err := store.Create(context.Background(), keys[1], []byte("west"))
	require.NoError(t, err)
	require.NotEqual(t, left.Group, right.Group)
	// 单片等待额度满额不能占用其他片的业务名额。
	for range cap(caller.cluster.storeLimits[0]) {
		caller.cluster.storeLimits[0] <- struct{}{}
	}
	_, err = store.Get(context.Background(), keys[0])
	require.ErrorIs(t, err, vivid.ErrorClusterStoreOverloaded)
	_, err = store.Get(context.Background(), keys[1])
	require.NoError(t, err)
	for range cap(caller.cluster.storeLimits[0]) {
		<-caller.cluster.storeLimits[0]
	}
	_, err = store.CompareAndSwap(context.Background(), keys[1], left, []byte("wrong scope"))
	require.ErrorIs(t, err, vivid.ErrorClusterStoreConflict)
	wrong := declaration
	wrong.Shards = append([]vivid.ClusterShardOptions(nil), declaration.Shards...)
	wrong.Shards[0].PrimaryDataCenter = ""
	mismatch := NewSystem(append(base(wrong), vivid.WithActorSystemRemoting(admissionSystemAddress(t)))...)
	require.NoError(t, mismatch.Start())
	t.Cleanup(func() { require.NoError(t, mismatch.Stop(3*time.Second)) })
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	_, err = mismatch.Cluster().Store("rooms").Get(ctx, keys[1])
	cancel()
	require.Error(t, err, "目录不一致的调用方不能访问碰巧相同的分片路径")
	// 同一进程内关闭控制组不参与本测试，两组仅靠各自多数派，未托管全局控制副本也可处理业务。
	require.NoError(t, east.Stop(3*time.Second))
	ctx, cancel = context.WithTimeout(context.Background(), 250*time.Millisecond)
	_, err = store.Get(ctx, keys[0])
	cancel()
	require.Error(t, err)
	right, err = store.CompareAndSwap(context.Background(), keys[1], right, []byte("west continues"))
	require.NoError(t, err, "独立分片不依赖另一个分片的多数派")
	first.Create = false
	east = start(first)
	require.Eventually(t, func() bool {
		record, err := store.Get(context.Background(), keys[0])
		return err == nil && string(record.Value) == "east" && record.Revision == left
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, store.Delete(context.Background(), keys[1], right))
	next, err := store.Create(context.Background(), keys[1], []byte("recreated"))
	require.NoError(t, err)
	require.Equal(t, right.Group, next.Group)
	require.Greater(t, next.Index, right.Index)
	require.ErrorIs(t, store.Delete(context.Background(), keys[1], right), vivid.ErrorClusterStoreConflict)
	_ = west
}
