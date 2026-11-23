package clusterstore

import (
	"path/filepath"
	"testing"
)

// BenchmarkRaftResponseTerm 包含响应校验、更高任期准备、真实 WAL 刷盘与状态发布，不包含网络。
func BenchmarkRaftResponseTerm(b *testing.B) {
	storage, err := CreateRaftStorage(filepath.Join(b.TempDir(), "term.wal"), RaftConfig{GroupID: "term-bench", NodeID: 1, Voters: []uint64{1, 2, 3}})
	if err != nil {
		b.Fatal(err)
	}
	defer storage.Close()
	node, err := NewRaftNode(storage)
	if err != nil {
		b.Fatal(err)
	}
	var term uint64
	b.ReportAllocs()
	for b.Loop() {
		term++
		message := RaftMessage{Cluster: node.cluster, Type: RaftAppendResponse, From: 2, To: 1, Term: term, Request: term}
		persistence, err := node.prepareTermResponse(message)
		if err != nil {
			b.Fatal(err)
		}
		if err := persistence.persist(); err != nil {
			b.Fatal(err)
		}
		if err := node.advancePersistence(persistence); err != nil {
			b.Fatal(err)
		}
		if node.hard.Term != term || node.role != RaftFollower || node.hard.Vote != 0 {
			b.Fatal("响应任期未正确发布")
		}
	}
}
