package actor

import (
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

// BenchmarkVirtualPlacementTCP 包含新身份首次查询、发现、认领、初始化及公开 Ask 业务应答。
// 使用固定迭代次数采样，避免为自动校准无限保留活跃实例；单投票成员不代表跨机房多数派。
func BenchmarkVirtualPlacementTCP(b *testing.B) {
	for _, mode := range []string{"automatic", "explicit"} {
		b.Run(mode, func(b *testing.B) {
			newAddress := func() string {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(b, err)
				address := listener.Addr().String()
				require.NoError(b, listener.Close())
				return address
			}
			address := newAddress()
			o := coordinationTestOptions(filepath.Join(b.TempDir(), "node.wal"), address)
			control := publicVirtualSystem(b, address, testCoordinationOption(o))
			waitCoordinationLeader(b, control)
			options := virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members}
			owner := publicVirtualSystem(b, newAddress(), testVirtualRoutingOption(options),
				vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
					return vivid.ActorFN(func(ctx vivid.ActorContext) {
						if _, ok := ctx.Message().(*Ref); ok {
							ctx.Reply(ctx.Ref())
						}
					})
				})))
			if mode == "explicit" {
				options.FirstCandidates = map[string]string{"worker": owner.Ref().GetAddress()}
			}
			caller := publicVirtualSystem(b, newAddress(), testVirtualRoutingOption(options))
			waitPlacementMembers(b, caller, address, owner.Ref().GetAddress(), caller.Ref().GetAddress())
			// 两种方式都预热网络与存储路径，不把首次建连混入默认选址对比。
			require.NoError(b, caller.Ask(caller.Cluster().VirtualRef("worker", "warm"), caller.Ref(), 3*time.Second).Wait())
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := caller.Ask(caller.Cluster().VirtualRef("worker", fmt.Sprint(i)), caller.Ref(), 3*time.Second).Wait(); err != nil {
					b.Fatalf("首次激活 %d 失败: %v", i, err)
				}
			}
			b.StopTimer()
		})
	}
}

// BenchmarkVirtualPlacementPreferred 测量在 1000 个成员中优先选择指定机房的候选排序。
func BenchmarkVirtualPlacementPreferred(b *testing.B) {
	members := make([]vivid.ClusterMember, 1000)
	for i := range members {
		members[i] = vivid.ClusterMember{Address: fmt.Sprintf("127.0.0.1:%d", 10000+i), Status: vivid.ClusterMemberStatusUp}
		if i%2 == 0 {
			members[i].DataCenter = "east"
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if len(virtualCandidates(virtualKey{"worker", "one"}, members, "east")) != len(members) {
			b.Fatal("候选数量不符")
		}
	}
}

// BenchmarkVirtualPlacementCandidates 只分解冷选址的成员过滤和排序，不包含快照查询与网络发现。
func BenchmarkVirtualPlacementCandidates(b *testing.B) {
	for _, count := range []int{10, 1000, 10000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			members := make([]vivid.ClusterMember, count)
			for i := range members {
				members[i] = vivid.ClusterMember{Address: fmt.Sprintf("127.0.0.1:%d", 10000+i), Status: vivid.ClusterMemberStatusUp}
			}
			b.ReportAllocs()
			for b.Loop() {
				if len(virtualCandidates(virtualKey{"worker", "one"}, members, "")) != count {
					b.Fatal("候选数量不符")
				}
			}
		})
	}
}
