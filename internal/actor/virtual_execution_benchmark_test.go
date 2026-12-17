package actor

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

// BenchmarkVirtualOwnershipValidationTCP 对比条件构造与固定条件复用，均执行真实本机 TCP 多数派读取。
// 单投票 WAL 和托管会话在计时前建立；本基准不含 Actor 邮箱及业务回调。
func BenchmarkVirtualOwnershipValidationTCP(b *testing.B) {
	addresses := make([]string, 2)
	for i := range addresses {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(b, err)
		addresses[i] = listener.Addr().String()
		require.NoError(b, listener.Close())
	}
	options := coordinationTestOptions(filepath.Join(b.TempDir(), "node.wal"), addresses[0])
	control := publicVirtualSystem(b, addresses[0], testCoordinationOption(options))
	waitCoordinationLeader(b, control)
	caller := publicVirtualSystem(b, addresses[1], testVirtualRoutingOption(virtualClusterTestOptions{GroupID: options.GroupID, Members: options.Members}))
	client := caller.virtualCoordinator.cluster.client
	ownership, err := client.claim(context.Background(), virtualKey{"worker", "validation"})
	require.NoError(b, err)
	command, err := clusterstore.VirtualOwnershipValidation(ownership)
	require.NoError(b, err)
	for _, prepared := range []bool{false, true} {
		name := "BuildCondition"
		if prepared {
			name = "PreparedCondition"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				if prepared {
					err = client.validateCommand(ctx, ownership, command)
				} else {
					err = client.validate(ctx, ownership)
				}
				cancel()
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestOwnedVirtual_ExecutionConditionDoesNotCacheAuthorization(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	options := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	system := publicVirtualSystem(t, address, testCoordinationOption(options), testVirtualRoutingOption(virtualClusterTestOptions{}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor { return vivid.ActorFN(virtualReply) })))
	waitCoordinationLeader(t, system)
	result, err := system.Ask(system.Cluster().VirtualRef("worker", "one"), 1).Result()
	require.NoError(t, err)
	physical := result.(vivid.ActorRef)
	m := waitVirtualMailbox(t, system, "one")
	first := m.validation
	require.NotNil(t, first)
	require.NoError(t, system.Ask(physical, 2).Wait())
	require.Same(t, first, m.validation, "固定编码条件应复用")
	client := system.virtualCoordinator.gate.backend.(*virtualOwnershipClient)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, client.release(ctx, first.ownership))
	require.ErrorIs(t, system.Ask(physical, 3).Wait(), vivid.ErrorVirtualOwnershipConflict, "持有同一编码也必须重新确认归属")
}

var benchmarkVirtualCondition clusterstore.Command

// BenchmarkVirtualActorRoundTripTCP 通过远端逻辑身份完成路由、宿主复核、业务回调及应答。
// 单投票协调节点、宿主和调用方各自监听 TCP；激活和连接预热在计时外，不缓存多数派授权。
func BenchmarkVirtualActorRoundTripTCP(b *testing.B) {
	addresses := make([]string, 3)
	for i := range addresses {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(b, err)
		addresses[i] = listener.Addr().String()
		require.NoError(b, listener.Close())
	}
	options := coordinationTestOptions(filepath.Join(b.TempDir(), "node.wal"), addresses[0])
	interval := vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterGossipInterval(200 * time.Millisecond))
	control := publicVirtualSystem(b, addresses[0], testCoordinationOption(options), interval)
	waitCoordinationLeader(b, control)
	routing := testVirtualRoutingOption(virtualClusterTestOptions{GroupID: options.GroupID, Members: options.Members,
		FirstCandidates: map[string]string{"worker": addresses[1]}, GossipInterval: 200 * time.Millisecond})
	owner := publicVirtualSystem(b, addresses[1], routing,
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
			return vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(*Ref); ok {
					ctx.Reply(ctx.Ref())
				}
			})
		})))
	caller := publicVirtualSystem(b, addresses[2], routing)
	waitVirtualControlReady(b, owner, caller)
	target, message := caller.Cluster().VirtualRef("worker", "roundtrip"), caller.Ref()
	physical, err := caller.Ask(target, message, 3*time.Second).Result()
	require.NoError(b, err)
	require.Equal(b, addresses[1], physical.(vivid.ActorRef).GetAddress())
	stream, err := caller.Cluster().VirtualCalls("worker", "roundtrip")
	require.NoError(b, err)
	defer stream.Close()
	for _, ordered := range []bool{false, true} {
		name := "LogicalAsk"
		if ordered {
			name = "OrderedCall"
		}
		b.Run(name, func(b *testing.B) {
			request := func() (vivid.Message, error) {
				if ordered {
					return stream.Call(context.Background(), message).Result()
				}
				return caller.Ask(target, message, 3*time.Second).Result()
			}
			_, err := request()
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				value, err := request()
				if err != nil {
					b.Fatal(err)
				}
				ref, ok := value.(vivid.ActorRef)
				if !ok || !physical.(vivid.ActorRef).Equals(ref) {
					b.Fatal("unexpected virtual Actor response")
				}
			}
		})
	}
}

// BenchmarkVirtualOwnershipCondition 仅分解固定条件构造成本，不代表网络或整次 Actor 调用耗时。
func BenchmarkVirtualOwnershipCondition(b *testing.B) {
	owner, err := clusterstore.NewVirtualOwner("127.0.0.1:9100")
	require.NoError(b, err)
	ownership := clusterstore.VirtualOwnership{Kind: "worker", Name: "condition", Owner: owner, Generation: 1}
	command, err := clusterstore.VirtualOwnershipValidation(ownership)
	require.NoError(b, err)
	for _, prepared := range []bool{false, true} {
		name := "BuildCondition"
		if prepared {
			name = "PreparedCondition"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				current := command
				if !prepared {
					current, err = clusterstore.VirtualOwnershipValidation(ownership)
					if err != nil {
						b.Fatal(err)
					}
				}
				benchmarkVirtualCondition = current
			}
		})
	}
}
