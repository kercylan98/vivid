// Package prometheus 将内核观测聚合导出为 Prometheus text 0.0.4。
package prometheus

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/kercylan98/vivid/pkg/observability"
)

// Source 可由 Observer 或应用的只读快照实现；调用必须快速返回。
type Source interface{ SnapshotSystem() observability.Snapshot }

type handler struct{ source Source }

// NewHandler 不监听端口，不注册全局 collector，也不启动抓取任务。
// 原 pkg/metrics/prometheus 与此包可分别挂载，不会自动合并同名指标。
func NewHandler(source Source) (http.Handler, error) {
	if source == nil {
		return nil, errors.New("observability/prometheus: source is nil")
	}
	v := reflect.ValueOf(source)
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return nil, errors.New("observability/prometheus: source is nil")
	}
	return &handler{source: source}, nil
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := h.render()
	if err != nil {
		http.Error(w, "observation snapshot cannot be exported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func labels(m observability.MetricSnapshot) string {
	return `kind="` + escape(string(m.Kind)) + `",phase="` + escape(string(m.Phase)) + `",layer="` + observability.NormalizeMetricLayer(m.Layer) + `",outcome="` + escape(string(m.Outcome)) + `",reason="` + escape(string(m.Reason)) + `"`
}

func escape(value string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`).Replace(value)
}

func (h *handler) render() (data []byte, err error) {
	defer func() {
		if recover() != nil {
			data, err = nil, errors.New("observability/prometheus: snapshot panic")
		}
	}()
	snapshot := h.source.SnapshotSystem()
	// 在写响应前完整校验，避免半份指标或重复系列。
	seen := make(map[string]struct{}, len(snapshot.Metrics))
	for _, m := range snapshot.Metrics {
		key := labels(m)
		if _, exists := seen[key]; exists {
			return nil, errors.New("observability/prometheus: duplicate metric series")
		}
		seen[key] = struct{}{}
		if len(m.Buckets) != len(m.Bounds)+1 || m.DurationSum < 0 || m.DurationMax < 0 {
			return nil, errors.New("observability/prometheus: invalid histogram")
		}
		var total uint64
		for _, n := range m.Buckets {
			if math.MaxUint64-total < n {
				return nil, errors.New("observability/prometheus: histogram overflow")
			}
			total += n
		}
		if total != m.DurationCount {
			return nil, errors.New("observability/prometheus: histogram count mismatch")
		}
		for i, bound := range m.Bounds {
			if bound < 0 || (i > 0 && bound <= m.Bounds[i-1]) {
				return nil, errors.New("observability/prometheus: unordered histogram bounds")
			}
		}
	}
	ordered := append([]observability.MetricSnapshot(nil), snapshot.Metrics...)
	slices.SortFunc(ordered, func(a, b observability.MetricSnapshot) int { return strings.Compare(labels(a), labels(b)) })
	var out bytes.Buffer
	fmt.Fprintln(&out, "# TYPE vivid_observation_events_total counter")
	for _, m := range ordered {
		fmt.Fprintf(&out, "vivid_observation_events_total{%s} %d\n", labels(m), m.Count)
	}
	fmt.Fprintln(&out, "# TYPE vivid_observation_duration_seconds histogram")
	for _, m := range ordered {
		var cumulative uint64
		for i, n := range m.Buckets {
			cumulative += n
			le := "+Inf"
			if i < len(m.Bounds) {
				le = strconv.FormatFloat(float64(m.Bounds[i])/1e9, 'g', -1, 64)
			}
			fmt.Fprintf(&out, "vivid_observation_duration_seconds_bucket{%s,le=%q} %d\n", labels(m), le, cumulative)
		}
		fmt.Fprintf(&out, "vivid_observation_duration_seconds_sum{%s} %s\n", labels(m), strconv.FormatFloat(float64(m.DurationSum)/1e9, 'g', -1, 64))
		fmt.Fprintf(&out, "vivid_observation_duration_seconds_count{%s} %d\n", labels(m), m.DurationCount)
	}
	c := snapshot.Coverage
	for _, item := range []struct {
		name  string
		value uint64
	}{
		{"recorded", c.Recorded}, {"sampled_out", c.SampledOut}, {"unsampled_errors", c.UnsampledErrors}, {"truncated_strings", c.TruncatedStrings}, {"dropped", c.Dropped}, {"evicted", c.Evicted},
		{"pressure_evicted", c.PressureEvicted}, {"pressure_dropped", c.PressureDropped},
		{"expired", c.Expired}, {"actor_evicted", c.ActorEvicted}, {"request_evicted", c.RequestEvicted},
		{"series_overflow", c.SeriesOverflow}, {"export_dropped", c.ExportDropped}, {"export_errors", c.ExportErrors}, {"exported", c.Exported},
	} {
		fmt.Fprintf(&out, "# TYPE vivid_observation_%s_total counter\nvivid_observation_%s_total %d\n", item.name, item.name, item.value)
	}
	fmt.Fprintf(&out, "# TYPE vivid_observation_buffer_items gauge\nvivid_observation_buffer_items %d\n", c.BufferItems)
	fmt.Fprintf(&out, "# TYPE vivid_observation_buffer_bytes gauge\nvivid_observation_buffer_bytes %d\n", c.BufferBytes)
	oldestKnown := 0
	if c.BufferItems > 0 && !c.OldestAt.IsZero() {
		oldestKnown = 1
		age := max(0, snapshot.At.Sub(c.OldestAt).Seconds())
		fmt.Fprintf(&out, "# TYPE vivid_observation_oldest_age_seconds gauge\nvivid_observation_oldest_age_seconds %g\n", age)
	}
	fmt.Fprintf(&out, "# TYPE vivid_observation_oldest_age_known gauge\nvivid_observation_oldest_age_known %d\n", oldestKnown)
	if err := renderPressures(&out, snapshot); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
