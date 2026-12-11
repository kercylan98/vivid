package clusterstore

import (
	"path/filepath"
	"testing"
)

// BenchmarkRaftIncoming 包含状态准备、真实 WAL 刷盘与应答接纳，不包含 Actor、网络与状态机应用。
func BenchmarkRaftIncoming(b *testing.B) {
	benchmarkRaftIncoming(b, false)
}

// BenchmarkRaftIncomingIO 使用相同入站负载诊断真实写入与 Sync，额外计时会影响结果。
// 只用于定位本地 I/O 成本，不能替代未插桩基准或解释为 CPU 执行时间。
func BenchmarkRaftIncomingIO(b *testing.B) {
	benchmarkRaftIncoming(b, true)
}

func benchmarkRaftIncoming(b *testing.B, diagnostic bool) {
	for _, tc := range []struct {
		name    string
		kind    RaftMessageType
		newTerm bool
	}{{"vote-new-term", RaftVoteRequest, true}, {"append-new-term", RaftAppendRequest, true}, {"append-same-term", RaftAppendRequest, false}} {
		b.Run(tc.name, func(b *testing.B) {
			storage, err := CreateRaftStorage(filepath.Join(b.TempDir(), "node.wal"), RaftConfig{GroupID: "incoming-bench", NodeID: 1, Voters: []uint64{1, 2, 3}})
			if err != nil {
				b.Fatal(err)
			}
			defer storage.Close()
			node, err := NewRaftNode(storage)
			if err != nil {
				b.Fatal(err)
			}
			var term, index, logTerm uint64
			data := make([]byte, 64)
			var measured *raftBenchmarkIO
			if diagnostic {
				measured = &raftBenchmarkIO{journalFile: storage.journal.file}
				storage.journal.file = measured
			}
			b.ReportAllocs()
			for b.Loop() {
				if term == 0 || tc.newTerm {
					term++
				}
				message := RaftMessage{Cluster: node.cluster, Type: tc.kind, From: 2, To: 1, Term: term, Index: index, LogTerm: logTerm}
				if tc.kind == RaftAppendRequest {
					message.Request, message.Commit = index+1, index+1
					message.Entries = []RaftEntry{{Index: index + 1, Term: term, Data: data}}
				}
				incoming, err := node.prepareIncoming(message)
				if err != nil {
					b.Fatal(err)
				}
				if err := incoming.persist(); err != nil {
					b.Fatal(err)
				}
				out, err := node.advanceIncoming(incoming)
				if err != nil || len(out) != 1 || out[0].Reject {
					b.Fatalf("入站请求失败: %v, %+v", err, out)
				}
				if tc.kind == RaftAppendRequest {
					index, logTerm = index+1, term
					if index%1024 == 0 {
						b.StopTimer()
						if measured != nil {
							storage.journal.file = measured.journalFile
						}
						if err := compactRaftBenchmark(node); err != nil {
							b.Fatal(err)
						}
						if measured != nil {
							measured.journalFile = storage.journal.file
							storage.journal.file = measured
						}
						b.StartTimer()
					}
				}
			}
			if measured != nil {
				measured.report(b)
			}
		})
	}
}
