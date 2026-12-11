package clusterstore

import "testing"

// BenchmarkRaftConfiguration_Normalize 测量成员校验与独立副本构造，不包含 WAL、Actor 或网络。
func BenchmarkRaftConfiguration_Normalize(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		name := "three-members"
		if count == maxRaftMembers {
			name = "maximum-members"
		}
		b.Run(name, func(b *testing.B) {
			config := RaftConfig{GroupID: "configuration-bench", NodeID: 1, Voters: []uint64{3, 2, 1}}
			for id := count; id > 3; id-- {
				config.Learners = append(config.Learners, uint64(id))
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := normalizeRaftConfig(config); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
