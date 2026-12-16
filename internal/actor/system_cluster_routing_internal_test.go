package actor

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestSystem_RoutingSnapshotCancellation(t *testing.T) {
	s := publicVirtualSystem(t, admissionSystemAddress(t), vivid.WithActorSystemClusterOptions(
		vivid.WithActorSystemClusterName("routing"),
		vivid.WithActorSystemClusterLaunchDelay(time.Hour)))
	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "deadline"}[expired], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			expected := context.Canceled
			if expired {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 20*time.Millisecond)
				defer stop()
				expected = context.DeadlineExceeded
			}
			result := make(chan error, 1)
			go func() {
				_, err := s.routingSnapshot(ctx)
				result <- err
			}()
			if !expired {
				cancel()
			}
			require.ErrorIs(t, receiveRetryResult(t, result), expected)
		})
	}
	// 取消路由等待不能结束共享加入；独立等待须由系统停止结束。
	joined := s.clusterReady(0)
	require.NoError(t, s.Stop(time.Second))
	require.ErrorIs(t, joined.Wait(), vivid.ErrorActorSystemStopped)
	_, err := s.routingSnapshot(context.Background())
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
}

func TestVirtualCluster_FirstAskDuringJoin(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	var activations, messages atomic.Int32
	owner := publicVirtualSystem(t, address, testCoordinationOption(o), testVirtualRoutingOption(virtualClusterTestOptions{}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
			activations.Add(1)
			return vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(*Ref); ok {
					messages.Add(1)
					ctx.Reply(ctx.Ref())
				}
			})
		})))
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t),
		testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members}),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterLaunchDelay(300*time.Millisecond)))
	ref := caller.Cluster().VirtualRef("worker", "one")
	// 首次调用不预热成员、会话或归属；等待加入计入原 Ask 预算。
	require.ErrorIs(t, caller.Ask(ref, caller.Ref(), 20*time.Millisecond).Wait(), vivid.ErrorFutureTimeout)
	result, err := caller.Ask(ref, caller.Ref(), 3*time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, address, result.(vivid.ActorRef).GetAddress())
	require.EqualValues(t, 1, activations.Load())
	require.EqualValues(t, 1, messages.Load(), "已超时且尚未入队的业务消息不能在加入后补发")
}
