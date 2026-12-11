package actor

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

// BenchmarkVirtualSessionRenewTCP 测量单次节点会话续约，包含本机 TCP、定位与单投票 WAL 刷盘。
// 不启动周期续约任务，不按 Actor 数量重复；会话创建和连接预热在计时外。
func BenchmarkVirtualSessionRenewTCP(b *testing.B) {
	addresses := make([]string, 2)
	for i := range addresses {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(b, err)
		addresses[i] = listener.Addr().String()
		require.NoError(b, listener.Close())
	}
	o := coordinationTestOptions(filepath.Join(b.TempDir(), "node.wal"), addresses[0])
	control := publicVirtualSystem(b, addresses[0], testCoordinationOption(o))
	waitCoordinationLeader(b, control)
	caller := publicVirtualSystem(b, addresses[1], testVirtualRoutingOption(virtualClusterTestOptions{GroupID: o.GroupID, Members: o.Members}))
	c := caller.virtualCoordinator.cluster.client
	session, err := c.writeSession(context.Background(), clusterstore.VirtualSession{Owner: c.currentOwner(), FailureTimeout: 10 * time.Second})
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		session, err = c.writeSession(context.Background(), session)
		if err != nil {
			b.Fatal(err)
		}
	}
}
