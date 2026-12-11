package clusterstore

import (
	"path/filepath"
	"testing"
)

// BenchmarkRaftLearnerReplication 包含单投票 Leader 提交、Learner 保存和复制确认，两份 WAL 均实际 Sync。
// 仅串行驱动固定配置核心，不包含 Actor、网络、状态机应用或动态加入。
func BenchmarkRaftLearnerReplication(b *testing.B) {
	nodes := make(map[uint64]*RaftNode)
	for id := uint64(1); id <= 2; id++ {
		storage, err := CreateRaftStorage(filepath.Join(b.TempDir(), "learner.wal"), RaftConfig{GroupID: "learner-bench", NodeID: id, Voters: []uint64{1}, Learners: []uint64{2}})
		if err != nil {
			b.Fatal(err)
		}
		defer storage.Close()
		nodes[id], err = NewRaftNode(storage)
		if err != nil {
			b.Fatal(err)
		}
	}
	drain := func(messages []RaftMessage) {
		for len(messages) > 0 {
			message := messages[0]
			messages = messages[1:]
			out, err := nodes[message.To].Step(message)
			if err != nil {
				b.Fatal(err)
			}
			messages = append(messages, out...)
		}
	}
	messages, err := nodes[1].Campaign()
	if err != nil {
		b.Fatal(err)
	}
	drain(messages)
	payload := make([]byte, 64)
	b.ReportAllocs()
	for b.Loop() {
		index, out, err := nodes[1].Propose(payload)
		if err != nil {
			b.Fatal(err)
		}
		drain(out)
		if nodes[1].hard.Commit != index || nodes[2].hard.Commit != index || nodes[1].peers[2].match != index || nodes[2].hard.Vote != 0 {
			b.Fatal("Learner 未完整保存并确认已提交日志")
		}
		if index%1024 == 0 {
			b.StopTimer()
			for _, node := range nodes {
				if err := compactRaftBenchmark(node); err != nil {
					b.Fatal(err)
				}
			}
			b.StartTimer()
		}
	}
}
