package actor

import (
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

// BenchmarkSystem_CoordinationLearnerQuery 包含公开本地查询、Actor调度与独立凭据构造，不含准备写入和网络。
func BenchmarkSystem_CoordinationLearnerQuery(b *testing.B) {
	for _, count := range []int{3, 256} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(b, err)
			address := listener.Addr().String()
			require.NoError(b, listener.Close())
			o := coordinationTestOptions(filepath.Join(b.TempDir(), "node.wal"), address)
			system := coordinationTestSystem(b, o)
			require.NoError(b, system.Start())
			waitCoordinationLeader(b, system)
			var status vivid.CoordinationStatus
			require.Eventually(b, func() bool {
				status, err = system.coordinationStatus(time.Second).Result()
				return err == nil && status.RegistrationRevision != 0
			}, 3*time.Second, 5*time.Millisecond)
			members := []clusterstore.RegisteredMember{{ID: 1, Address: address}}
			for id := 2; id <= count; id++ {
				members = append(members, clusterstore.RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
			}
			command, err := clusterstore.RegisterMembersCommand(status.RegistrationRevision, members)
			require.NoError(b, err)
			message, err := system.Ask(system.coordinationRef, clusterstore.RaftRuntimeExecute{Command: command}, 3*time.Second).Result()
			require.NoError(b, err)
			result := message.(clusterstore.RaftRuntimeExecution)
			require.NoError(b, result.Err)
			require.True(b, result.Result.Applied)
			prepared, err := system.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: uint64(count), Address: members[count-1].Address}).Result()
			require.NoError(b, err)
			require.NotNil(b, prepared.Bootstrap)
			b.ReportAllocs()
			for b.Loop() {
				result, err := system.coordinationLearner(uint64(count), time.Second).Result()
				if err != nil || result.Bootstrap == nil || result.ReservationRevision != prepared.ReservationRevision {
					b.Fatalf("准备查询失败: %v", err)
				}
			}
		})
	}
}
