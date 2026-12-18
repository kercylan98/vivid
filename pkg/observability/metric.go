package observability

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const metricShardCount = 8

type metricShard struct {
	mu               sync.Mutex
	count, durations uint64
	sum, max         int64
	buckets          []uint64
}

type metric struct {
	mu               metricSnapshotGate
	count, durations uint64 // 只由快照门更新，不参与写入竞争
	sum, max         int64
	buckets          []uint64
	bounds           []time.Duration
	shards           [metricShardCount]metricShard
	next             atomic.Uint64
	bindings         atomic.Uint64
}

func newMetric(bounds []time.Duration) *metric {
	m := &metric{bounds: bounds, buckets: make([]uint64, len(bounds)+1)}
	m.mu.metric = m
	for index := range m.shards {
		m.shards[index].buckets = make([]uint64, len(bounds)+1)
	}
	return m
}

// MetricHandle 预绑定固定指标维度和一个分片，只累积指标，不写入诊断事件。
// 句柄不占额外系列；复制后可并发使用，不保存 Actor 或消息引用。
type MetricHandle struct {
	observer *Observer
	metric   *metric
	shard    *metricShard
	overflow bool
}

// BindMetric 的系列仍受 MaxSeries 约束；超额绑定指向固定 overflow 系列。
// Off 返回零句柄且不登记系列。应在初始化时绑定常用维度，避免逐条查询注册表。
func (o *Observer) BindMetric(e Event) MetricHandle {
	if !o.Enabled() {
		return MetricHandle{}
	}
	key := metricKey{kind: validKind(e.Kind), phase: validPhase(e.Phase), layer: NormalizeMetricLayer(e.Layer), outcome: validOutcome(e.Outcome), reason: validReason(e.Reason)}
	value, ok := o.metrics.Load(key)
	overflow := false
	if !ok {
		value, overflow = o.registerMetric(key)
	}
	m := value.(*metric)
	return MetricHandle{observer: o, metric: m, shard: &m.shards[(m.bindings.Add(1)-1)%metricShardCount], overflow: overflow}
}

// Record 按事实发生处的真实时长计量；非正值只增加事件计数。
func (h MetricHandle) Record(duration time.Duration) {
	if h.metric == nil || !h.observer.Enabled() {
		return
	}
	if h.overflow {
		saturatingIncrement(&h.observer.seriesOverflow)
	}
	h.metric.record(h.shard, duration)
}

func (m *metric) record(shard *metricShard, duration time.Duration) {
	bucket := 0
	if duration > 0 {
		bucket = sort.Search(len(m.bounds), func(i int) bool { return duration <= m.bounds[i] })
	}
	shard.mu.Lock()
	defer shard.mu.Unlock()
	// 计数饱和后不再增加该分片的样本，桶总和始终等于 duration count。
	if shard.count == math.MaxUint64 {
		return
	}
	shard.count++
	if duration <= 0 {
		return
	}
	shard.durations++
	shard.sum = saturatingSum(shard.sum, int64(duration))
	if int64(duration) > shard.max {
		shard.max = int64(duration)
	}
	shard.buckets[bucket]++
}

// 快照门只串行化读者；写入方只取得一个分片锁。
// 每个分片在短锁内复制，合并在锁外执行，不持有多个写入锁。
type metricSnapshotGate struct {
	mu     sync.Mutex
	metric *metric
}

func (g *metricSnapshotGate) Lock() {
	g.mu.Lock()
	m := g.metric
	m.count, m.durations, m.sum, m.max = 0, 0, 0, 0
	clear(m.buckets)
	var buckets [65]uint64
	for index := range m.shards {
		shard := &m.shards[index]
		shard.mu.Lock()
		count, durations, sum, maximum := shard.count, shard.durations, shard.sum, shard.max
		copy(buckets[:len(m.buckets)], shard.buckets)
		shard.mu.Unlock()
		m.count = saturatingCount(m.count, count)
		m.durations = saturatingCount(m.durations, durations)
		m.sum = saturatingSum(m.sum, sum)
		if maximum > m.max {
			m.max = maximum
		}
		for bucket := range m.buckets {
			m.buckets[bucket] = saturatingCount(m.buckets[bucket], buckets[bucket])
		}
	}
	// 跨分片的总计数也可能饱和，统一裁剪桶总量，保持导出的直方图可验证。
	remaining := m.durations
	for index, value := range m.buckets {
		if value > remaining {
			value = remaining
			m.buckets[index] = value
		}
		remaining -= value
	}
}

func (g *metricSnapshotGate) Unlock() { g.mu.Unlock() }

func saturatingCount(a, b uint64) uint64 {
	if math.MaxUint64-a < b {
		return math.MaxUint64
	}
	return a + b
}
func saturatingSum(a, b int64) int64 {
	if math.MaxInt64-a < b {
		return math.MaxInt64
	}
	return a + b
}
func saturatingIncrement(value *atomic.Uint64) {
	for {
		old := value.Load()
		if old == math.MaxUint64 || value.CompareAndSwap(old, old+1) {
			return
		}
	}
}
