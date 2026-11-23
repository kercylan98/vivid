package clusterstore

import (
	"time"

	"github.com/kercylan98/vivid/pkg/metrics"
)

// raftStorageMetrics 只在启用指标的协调节点安装，不改变串行持久化及确认顺序。
// 在途值可从系统指标直接读取，不等待被存储占用的协调 Actor 消息线程。
type raftStorageMetrics struct {
	raftNodeStorage
	inProgress metrics.Gauge
	duration   metrics.Histogram
	failed     metrics.Counter
}

func newRaftStorageMetrics(storage raftNodeStorage, collector metrics.Metrics) *raftStorageMetrics {
	return &raftStorageMetrics{raftNodeStorage: storage,
		inProgress: collector.Gauge(metrics.CoordinationStorageInProgressGauge),
		duration:   collector.Histogram(metrics.CoordinationStorageDurationSecondsHistogram),
		failed:     collector.Counter(metrics.CoordinationStorageFailedTotalCounter)}
}

func (s *raftStorageMetrics) persist(operation func() error) (err error) {
	start := time.Now()
	s.inProgress.Inc()
	defer func() {
		s.inProgress.Dec()
		s.duration.Observe(time.Since(start).Seconds())
		if err != nil {
			s.failed.Inc()
		}
	}()
	return operation()
}

func (s *raftStorageMetrics) Save(update RaftUpdate) error {
	return s.persist(func() error { return s.raftNodeStorage.Save(update) })
}

func (s *raftStorageMetrics) Compact(data []byte) error {
	return s.persist(func() error { return s.raftNodeStorage.Compact(data) })
}

func (s *raftStorageMetrics) InstallSnapshot(snapshot RaftSnapshot) error {
	return s.persist(func() error { return s.raftNodeStorage.InstallSnapshot(snapshot) })
}
