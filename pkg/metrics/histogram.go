package metrics

import "sync"

// Histogram 表示直方图指标，用于记录值的分布。
type Histogram interface {
	// Observe 记录一个观察值。
	Observe(value float64)
}

// histogram 在同一锁内发布一次观察，快照中的次数、总和与极值对应同一观察位置。
type histogram struct {
	mu      sync.RWMutex
	count   uint64
	sum     float64
	min     float64
	max     float64
	values  []float64 // 保留最初的有限样本用于详细分析
	maxSize int       // 限制存储的值数量，避免内存泄漏
}

// HistogramSnapshot 表示直方图的快照。
type HistogramSnapshot struct {
	Count  uint64    // 观察次数
	Sum    float64   // 总和
	Min    float64   // 最小值
	Max    float64   // 最大值
	Values []float64 // 默认实现最多保留最初 1000 个样本，不代表完整分布或当前窗口
}

// Empty 返回是否无观察值（Count == 0）。
func (s HistogramSnapshot) Empty() bool {
	return s.Count == 0
}

// HasSamples 返回是否至少有一次观察（Count > 0）。
func (s HistogramSnapshot) HasSamples() bool {
	return s.Count > 0
}

// Mean 返回平均值 Sum/Count；无观察时返回 0。
func (s HistogramSnapshot) Mean() float64 {
	if s.Count == 0 {
		return 0
	}
	return s.Sum / float64(s.Count)
}

// MinOrZero 返回最小值；无观察时返回 0。
func (s HistogramSnapshot) MinOrZero() float64 {
	return s.Min
}

// MaxOrZero 返回最大值；无观察时返回 0。
func (s HistogramSnapshot) MaxOrZero() float64 {
	return s.Max
}

func newHistogram() *histogram {
	return &histogram{
		maxSize: 1000, // 默认最多存储 1000 个值
	}
}

func (h *histogram) Observe(value float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.count == 0 || value < h.min {
		h.min = value
	}
	if h.count == 0 || value > h.max {
		h.max = value
	}
	h.count++
	h.sum += value
	if len(h.values) < h.maxSize {
		h.values = append(h.values, value)
	}
}

func (h *histogram) Snapshot() HistogramSnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()

	snapshot := HistogramSnapshot{
		Count: h.count,
		Sum:   h.sum,
		Min:   h.min,
		Max:   h.max,
	}

	// 复制值数组
	if len(h.values) > 0 {
		snapshot.Values = make([]float64, len(h.values))
		copy(snapshot.Values, h.values)
	}

	return snapshot
}
