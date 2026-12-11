package clusterstore

import (
	"testing"
	"time"
)

// raftBenchmarkIO 只包装真实文件，不改变写入和刷盘语义；由基准串行使用。
type raftBenchmarkIO struct {
	journalFile
	writeTime, syncTime time.Duration
	writes, syncs       int
	bytes               int64
}

func (f *raftBenchmarkIO) WriteAt(data []byte, offset int64) (int, error) {
	started := time.Now()
	n, err := f.journalFile.WriteAt(data, offset)
	f.writeTime += time.Since(started)
	f.writes++
	f.bytes += int64(n)
	return n, err
}

func (f *raftBenchmarkIO) Sync() error {
	started := time.Now()
	err := f.journalFile.Sync()
	f.syncTime += time.Since(started)
	f.syncs++
	return err
}

func (f *raftBenchmarkIO) report(b *testing.B) {
	if f.writes != b.N || f.syncs != b.N {
		b.Fatalf("入站持久化次数不匹配: writes=%d, syncs=%d, operations=%d", f.writes, f.syncs, b.N)
	}
	count := float64(b.N)
	b.ReportMetric(float64(f.writeTime.Nanoseconds())/count, "write-ns/op")
	b.ReportMetric(float64(f.syncTime.Nanoseconds())/count, "sync-ns/op")
	b.ReportMetric(float64((b.Elapsed()-f.writeTime-f.syncTime).Nanoseconds())/count, "non-io-ns/op")
	b.ReportMetric(float64(f.writes)/count, "writes/op")
	b.ReportMetric(float64(f.syncs)/count, "syncs/op")
	b.ReportMetric(float64(f.bytes)/count, "wal-B/op")
}
