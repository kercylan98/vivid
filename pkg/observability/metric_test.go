package observability

import (
	"math"
	"sync"
	"testing"
	"time"
)

func metricTestEvent() Event {
	return Event{Kind: KindMessage, Phase: PhaseReturn, Outcome: OutcomeOK, Layer: "handler"}
}

func TestMetricHandlesBindOnceAndDistributeFixedShards(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics})
	var handles [metricShardCount * 3]MetricHandle
	shards := make(map[*metricShard]int)
	for index := range handles {
		handles[index] = o.BindMetric(metricTestEvent())
		shards[handles[index].shard]++
	}
	if len(shards) != metricShardCount {
		t.Fatalf("bindings use %d shards", len(shards))
	}
	for _, count := range shards {
		if count != 3 {
			t.Fatal("bindings do not spread evenly")
		}
	}
	for _, handle := range handles {
		handle.Record(time.Microsecond)
	}
	metric := o.SnapshotSystem().Metrics[0]
	if metric.Count != uint64(len(handles)) || metric.DurationSum != int64(len(handles))*int64(time.Microsecond) {
		t.Fatalf("bound records lost: %+v", metric)
	}
	// 登记表不参与已绑定句柄的记录；只读缓存只能在快照门内访问。
	key := metricKey{kind: KindMessage, phase: PhaseReturn, layer: "handler", outcome: OutcomeOK, reason: ReasonNone}
	o.metrics.Delete(key)
	handles[0].Record(time.Microsecond)
	m := handles[0].metric
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.count != uint64(len(handles)+1) {
		t.Fatal("bound record depended on registry lookup")
	}
}

func TestMetricHandlesShareBoundedOverflowAndCountActualRecords(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics, MaxSeries: 2})
	first := o.BindMetric(metricTestEvent())
	other := o.BindMetric(Event{Kind: KindRequest, Phase: PhaseSend, Outcome: OutcomePending})
	third := o.BindMetric(Event{Kind: KindStore, Phase: PhasePersist, Outcome: OutcomeError})
	if !other.overflow || !third.overflow || other.metric != third.metric {
		t.Fatal("overflow bindings expanded series")
	}
	if o.SnapshotSystem().Coverage.SeriesOverflow != 0 {
		t.Fatal("binding counted as an observed overflow event")
	}
	first.Record(0)
	other.Record(time.Second)
	third.Record(time.Second)
	s := o.SnapshotSystem()
	if len(s.Metrics) != 2 || s.Coverage.SeriesOverflow != 2 {
		t.Fatalf("bounded overflow coverage failed: %+v", s)
	}
}

func TestMetricShardSnapshotsStayConsistentWhileWritersRun(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics})
	const workers, records = 32, 1000
	var wg sync.WaitGroup
	for range workers {
		handle := o.BindMetric(metricTestEvent())
		wg.Go(func() {
			for range records {
				handle.Record(time.Microsecond)
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for {
		s := o.SnapshotSystem()
		for _, row := range s.Metrics {
			var buckets uint64
			for _, value := range row.Buckets {
				buckets += value
			}
			if buckets != row.DurationCount || row.DurationCount != row.Count || row.DurationSum != int64(row.DurationCount)*int64(time.Microsecond) {
				t.Fatalf("inconsistent partial histogram: %+v", row)
			}
		}
		select {
		case <-done:
			row := o.SnapshotSystem().Metrics[0]
			if row.Count != workers*records {
				t.Fatalf("shard merge lost records: %+v", row)
			}
			return
		default:
		}
	}
}

func TestMetricSnapshotGateDoesNotExcludeWriters(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics})
	handle := o.BindMetric(metricTestEvent())
	m := handle.metric
	m.mu.Lock()
	done := make(chan struct{})
	go func() { handle.Record(time.Microsecond); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		m.mu.Unlock()
		t.Fatal("snapshot reader gate blocked a writer")
	}
	m.mu.Unlock()
	if row := o.SnapshotSystem().Metrics[0]; row.Count != 1 {
		t.Fatal("writer under snapshot gate disappeared")
	}
}

func TestMetricBlockedShardDoesNotBlockOtherShardWriters(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics})
	first := o.BindMetric(metricTestEvent())
	second := o.BindMetric(metricTestEvent())
	first.shard.mu.Lock()
	snapshotDone := make(chan struct{})
	go func() { _ = o.SnapshotSystem(); close(snapshotDone) }()
	writeDone := make(chan struct{})
	go func() { second.Record(time.Microsecond); close(writeDone) }()
	select {
	case <-writeDone:
	case <-time.After(time.Second):
		first.shard.mu.Unlock()
		<-snapshotDone
		t.Fatal("snapshot copied unrelated shards under one write lock")
	}
	first.shard.mu.Unlock()
	select {
	case <-snapshotDone:
	case <-time.After(time.Second):
		t.Fatal("snapshot did not resume")
	}
}

func TestMetricSaturationKeepsHistogramAndSumValid(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics, DurationBounds: []time.Duration{time.Second}})
	handle := o.BindMetric(metricTestEvent())
	m := handle.metric
	for index := range 2 {
		shard := &m.shards[index]
		shard.count, shard.durations = math.MaxUint64-1, math.MaxUint64-1
		shard.sum, shard.max = math.MaxInt64-1, int64(time.Second)
		shard.buckets[index] = math.MaxUint64 - 1
	}
	handle.Record(time.Second)
	handle.Record(time.Second)
	row := o.SnapshotSystem().Metrics[0]
	if row.Count != math.MaxUint64 || row.DurationCount != math.MaxUint64 || row.DurationSum != math.MaxInt64 {
		t.Fatalf("aggregate overflowed: %+v", row)
	}
	var sum uint64
	for _, bucket := range row.Buckets {
		if math.MaxUint64-sum < bucket {
			t.Fatal("histogram bucket total overflowed")
		}
		sum += bucket
	}
	if sum != row.DurationCount || row.DurationCount > row.Count {
		t.Fatalf("saturated buckets inconsistent: %+v", row)
	}
}

func TestMetricHandleOffAndClosedDoNotAllocateOrWrite(t *testing.T) {
	o := newTestObserver(t, Options{})
	if allocations := testing.AllocsPerRun(100, func() { o.BindMetric(metricTestEvent()).Record(time.Microsecond) }); allocations != 0 {
		t.Fatalf("Off binding allocated: %v", allocations)
	}
	var nilHandle MetricHandle
	nilHandle.Record(time.Second)
	active := newTestObserver(t, Options{Mode: Metrics})
	handle := active.BindMetric(metricTestEvent())
	if allocations := testing.AllocsPerRun(100, func() { handle.Record(time.Microsecond) }); allocations != 0 {
		t.Fatalf("bound record allocated: %v", allocations)
	}
	before := active.SnapshotSystem().Metrics[0]
	handle.Record(0)
	active.closed.Store(true)
	handle.Record(time.Second)
	if row := active.SnapshotSystem().Metrics[0]; row.Count != before.Count+1 || row.DurationCount != before.DurationCount {
		t.Fatalf("closed handle wrote records: %+v", row)
	}
}
