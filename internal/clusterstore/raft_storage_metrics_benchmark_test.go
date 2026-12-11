package clusterstore

import (
	"testing"

	"github.com/kercylan98/vivid/pkg/metrics"
)

// BenchmarkRaftStorageMetrics_Save 对比同一真实 WAL 单条保存，计时包含校验、写入和 Sync。
// 固定迭代采样；不包含创建、恢复、网络、多数派复制或状态机应用。
func BenchmarkRaftStorageMetrics_Save(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(b *testing.B) {
			disk, _ := createRaftStorage(b)
			var storage raftNodeStorage = disk
			if enabled {
				storage = newRaftStorageMetrics(storage, metrics.NewDefaultMetrics())
			}
			update := RaftUpdate{HardState: RaftHardState{Term: 1, Vote: 1}, Entries: []RaftEntry{{Term: 1, Data: make([]byte, 64)}}}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				update.Entries[0].Index = uint64(i + 1)
				update.HardState.Commit = uint64(i + 1)
				if err := storage.Save(update); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
		})
	}
}
