package clusterstore

import (
	"time"

	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/kercylan98/vivid/pkg/observability"
)

// raftStorageMetrics 只在启用指标的协调节点安装，不改变串行持久化及确认顺序。
// 在途值可从系统指标直接读取，不等待尚未结束的后台存储操作。
type raftStorageMetrics struct {
	raftNodeStorage
	inProgress  metrics.Gauge
	duration    metrics.Histogram
	failed      metrics.Counter
	observation *observability.Observer
	group       [32]byte
	pressureID  string
}

func newRaftStorageMetrics(storage raftNodeStorage, collector metrics.Metrics) *raftStorageMetrics {
	return &raftStorageMetrics{raftNodeStorage: storage,
		inProgress: collector.Gauge(metrics.CoordinationStorageInProgressGauge),
		duration:   collector.Histogram(metrics.CoordinationStorageDurationSecondsHistogram),
		failed:     collector.Counter(metrics.CoordinationStorageFailedTotalCounter)}
}

func (s *raftStorageMetrics) persist(operation func() error) (err error) {
	start := time.Now()
	if s.observation.Enabled() && s.pressureID != "" {
		s.observation.UpdatePressure(observability.PressureSnapshot{Component: observability.PressureStorePersist, InstanceID: s.pressureID, Group: s.group, Availability: observability.Available, PendingItems: 1, CapacityItems: 1, ItemsKnown: true, CapacityItemsKnown: true, OldestAt: start, OldestKnown: true, AgeOrigin: observability.AgeAdmitted})
	}
	if s.inProgress != nil {
		s.inProgress.Inc()
	}
	defer func() {
		elapsed := time.Since(start)
		if s.inProgress != nil {
			s.inProgress.Dec()
			s.duration.Observe(elapsed.Seconds())
		}
		if err != nil && s.failed != nil {
			s.failed.Inc()
		}
		if s.observation.Enabled() {
			if s.pressureID != "" {
				s.observation.UpdatePressure(observability.PressureSnapshot{Component: observability.PressureStorePersist, InstanceID: s.pressureID, Group: s.group, Availability: observability.Available, ItemsKnown: true, CapacityItems: 1, CapacityItemsKnown: true, OldestKnown: true, AgeOrigin: observability.AgeAdmitted})
			}
			outcome, reason := observability.OutcomeOK, observability.ReasonNone
			if err != nil {
				outcome, reason = observability.OutcomeError, observability.ReasonUnavailable
			}
			s.observation.Record(observability.Event{Group: s.group, Kind: observability.KindStore, Phase: observability.PhasePersist, Outcome: outcome, Reason: reason, Layer: "raft.wal", Duration: elapsed})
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
