package clusterstore

import (
	"path/filepath"
	"testing"
)

// BenchmarkRaftElection 包含本地竞选、基准选票驱动的当选与空操作持久化，不包含网络或远端存储。
func BenchmarkRaftElection(b *testing.B) {
	for _, tc := range []struct {
		name   string
		voters []uint64
	}{{"single-voter", []uint64{1}}, {"three-voters", []uint64{1, 2, 3}}} {
		b.Run(tc.name, func(b *testing.B) {
			storage, err := CreateRaftStorage(filepath.Join(b.TempDir(), "election.wal"), RaftConfig{GroupID: "election-bench", NodeID: 1, Voters: tc.voters})
			if err != nil {
				b.Fatal(err)
			}
			defer storage.Close()
			node, err := NewRaftNode(storage)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				node.follow(0)
				if err := benchmarkElectionRound(node); err != nil {
					b.Fatal(err)
				}
				last, err := storage.LastIndex()
				if err != nil || node.role != RaftLeader || node.hard.Vote != 1 {
					b.Fatalf("竞选未正确完成: %v", err)
				}
				if last%1024 == 0 {
					b.StopTimer()
					// 维护只为限制日志保留；模拟复制确认与压缩均不计入竞选耗时。
					if len(tc.voters) > 1 {
						for node.hard.Commit < last {
							if err := acknowledgeStorageProposal(node); err != nil {
								b.Fatal(err)
							}
						}
					}
					if err := compactRaftBenchmark(node); err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
				}
			}
		})
	}
}

func benchmarkElectionRound(node *RaftNode) error {
	election, err := node.prepareCampaign()
	if err != nil {
		return err
	}
	if err := election.persist(); err != nil {
		return err
	}
	if _, err := node.advanceElection(election); err != nil {
		return err
	}
	if len(node.config.Voters) == 1 {
		return nil
	}
	m := RaftMessage{Cluster: node.cluster, Type: RaftVoteResponse, From: 2, To: 1, Term: node.hard.Term}
	election, err = node.prepareElection(m)
	if err != nil {
		return err
	}
	if err := election.persist(); err != nil {
		return err
	}
	_, err = node.advanceElection(election)
	return err
}
