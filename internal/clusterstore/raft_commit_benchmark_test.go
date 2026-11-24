package clusterstore

import (
	"path/filepath"
	"testing"
)

// BenchmarkRaftMajorityCommit 包含本地追加、匹配批次确认与提交刷盘，不包含 Actor 或网络。
// 确认由基准驱动，不代表远端 WAL 已实际刷盘，也不代表多节点端到端延迟。
func BenchmarkRaftMajorityCommit(b *testing.B) {
	storage, err := CreateRaftStorage(filepath.Join(b.TempDir(), "node.wal"), RaftConfig{GroupID: "commit-bench", NodeID: 1, Voters: []uint64{1, 2, 3}})
	if err != nil {
		b.Fatal(err)
	}
	defer storage.Close()
	node, err := NewRaftNode(storage)
	if err != nil {
		b.Fatal(err)
	}
	campaignStorageNode(b, node)
	data := make([]byte, 64)
	b.ReportAllocs()
	for b.Loop() {
		index, _, err := node.Propose(data)
		if err != nil {
			b.Fatal(err)
		}
		// 同时消费提交广播后的心跳确认，使下一轮从没有在途批次的同一边界开始。
		for count := 0; node.peers[2].request != 0; count++ {
			if count > 4 {
				b.Fatal("复制确认没有结束")
			}
			peer := node.peers[2]
			message := RaftMessage{Cluster: node.cluster, Type: RaftAppendResponse, From: 2, To: 1,
				Term: node.hard.Term, Request: peer.request, Index: peer.previous, Match: peer.sent}
			commit, _, err := node.prepareCommit(message)
			if err != nil {
				b.Fatal(err)
			}
			if commit != nil {
				if err := commit.persist(); err != nil {
					b.Fatal(err)
				}
				if _, err := node.advanceCommitSave(commit); err != nil {
					b.Fatal(err)
				}
			}
		}
		if node.hard.Commit != index {
			b.Fatal("确认未提交本次提案")
		}
		if index%1024 == 0 {
			b.StopTimer()
			if err := compactRaftBenchmark(node); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	}
}
