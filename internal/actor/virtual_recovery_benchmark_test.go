package actor

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

// BenchmarkVirtualRecoveryLookupTCP 包含公开归属查询、本机 TCP 和单投票节点的一致性读取。
// 查询不存在的身份，不激活业务、不写 WAL，不代表跨机房或撤销操作的延迟。
func BenchmarkVirtualRecoveryLookupTCP(b *testing.B) {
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
	require.NoError(b, caller.ClusterReady(3*time.Second).Wait())
	var api vivid.ActorSystem = caller
	require.NoError(b, api.LookupVirtualActorOwnership("worker", "one").Wait())
	b.ReportAllocs()
	for b.Loop() {
		result, err := api.LookupVirtualActorOwnership("worker", "one").Result()
		if err != nil || result.Exists {
			b.Fatalf("归属查询失败: %v, exists=%v", err, result.Exists)
		}
	}
}
