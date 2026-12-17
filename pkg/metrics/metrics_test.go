package metrics_test

import (
	"sync"
	"testing"

	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

func TestHistogram_ZeroExtremaAndBoundedSamples(t *testing.T) {
	for _, values := range [][]float64{{0, 1, 2}, {0, -1, -2}, {-3, 0, 3}} {
		m := metrics.NewDefaultMetrics()
		h := m.Histogram("duration")
		for _, value := range values {
			h.Observe(value)
		}
		snapshot, ok := m.Snapshot().Histogram("duration")
		require.True(t, ok)
		require.Equal(t, min(values[0], values[1], values[2]), snapshot.Min)
		require.Equal(t, max(values[0], values[1], values[2]), snapshot.Max)
	}
	m := metrics.NewDefaultMetrics()
	h := m.Histogram("duration")
	for range 1200 {
		h.Observe(1)
	}
	snapshot, _ := m.Snapshot().Histogram("duration")
	require.EqualValues(t, 1200, snapshot.Count)
	require.Equal(t, float64(1200), snapshot.Sum)
	require.Len(t, snapshot.Values, 1000)
	snapshot.Values[0] = 99
	fresh, _ := m.Snapshot().Histogram("duration")
	require.Equal(t, float64(1), fresh.Values[0])
}

func TestHistogram_ConcurrentSnapshotIsCoherent(t *testing.T) {
	m := metrics.NewDefaultMetrics()
	h := m.Histogram("duration")
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 2000 {
					h.Observe(1)
				}
			})
		}
		wg.Wait()
		close(done)
	}()
	for {
		snapshot, _ := m.Snapshot().Histogram("duration")
		require.Equal(t, float64(snapshot.Count), snapshot.Sum)
		select {
		case <-done:
			snapshot, _ = m.Snapshot().Histogram("duration")
			require.EqualValues(t, 8000, snapshot.Count)
			require.Equal(t, float64(8000), snapshot.Sum)
			return
		default:
		}
	}
}

func BenchmarkHistogram_Observe(b *testing.B) {
	for _, parallel := range []bool{false, true} {
		name := "serial"
		if parallel {
			name = "parallel"
		}
		b.Run(name, func(b *testing.B) {
			m := metrics.NewDefaultMetrics()
			h := m.Histogram("duration")
			for range 1000 {
				h.Observe(1)
			}
			b.ReportAllocs()
			b.ResetTimer()
			if parallel {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						h.Observe(1)
					}
				})
			} else {
				for range b.N {
					h.Observe(1)
				}
			}
			b.StopTimer()
			snapshot, _ := m.Snapshot().Histogram("duration")
			if snapshot.Count != uint64(b.N)+1000 || snapshot.Sum != float64(b.N+1000) {
				b.Fatal("histogram lost observations")
			}
		})
	}
}
