package actor

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

// BenchmarkVirtualClusterTCPAsk 包含公开 Ask、命中路由、归属复核、本机 TCP 和业务应答。
func BenchmarkVirtualClusterTCPAsk(b *testing.B) {
	addresses := make([]string, 2)
	for i := range addresses {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(b, err)
		addresses[i] = listener.Addr().String()
		require.NoError(b, listener.Close())
	}
	o := coordinationTestOptions(filepath.Join(b.TempDir(), "node.wal"), addresses[0])
	owner := publicVirtualSystem(b, addresses[0], testCoordinationOption(o), testVirtualRoutingOption(virtualClusterTestOptions{}),
		vivid.WithActorSystemVirtualActorProvider("worker", vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
			return vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(*Ref); ok {
					ctx.Reply(ctx.Ref())
				}
			})
		})))
	waitCoordinationLeader(b, owner)
	caller := publicVirtualSystem(b, addresses[1], testVirtualRoutingOption(virtualClusterTestOptions{
		GroupID: o.GroupID, Members: o.Members, FirstCandidates: map[string]string{"worker": addresses[0]},
	}))
	require.NoError(b, caller.Cluster().Ready(3*time.Second).Wait())
	identity := caller.Cluster().VirtualRef("worker", "one")
	require.NoError(b, caller.Ask(identity, caller.Ref(), time.Second).Wait())
	b.ReportAllocs()
	for b.Loop() {
		if err := caller.Ask(identity, caller.Ref(), time.Second).Wait(); err != nil {
			b.Fatal(err)
		}
	}
}
