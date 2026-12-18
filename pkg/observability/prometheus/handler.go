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
	return labelEscaper.Replace(value)
}

// Replacer 构建后可并发使用，避免每个标签值重复建立转义表。
var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

type metricRow struct {
	metric *observability.MetricSnapshot
	labels string
}

func writeSample(out *bytes.Buffer, name, labels string, value uint64) {
	out.WriteString(name)
	out.WriteByte('{')
	out.WriteString(labels)
	out.WriteString("} ")
	var number [20]byte
	out.Write(strconv.AppendUint(number[:0], value, 10))
	out.WriteByte('\n')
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
	ordered := make([]metricRow, len(snapshot.Metrics))
	for index := range snapshot.Metrics {
		m := &snapshot.Metrics[index]
		key := labels(*m)
		if _, exists := seen[key]; exists {
			return nil, errors.New("observability/prometheus: duplicate metric series")
		}
		seen[key] = struct{}{}
		// 同一系列的校验、排序和全部样本复用一次生成的标签。
		ordered[index] = metricRow{metric: m, labels: key}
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
	slices.SortFunc(ordered, func(a, b metricRow) int { return strings.Compare(a.labels, b.labels) })
	var out bytes.Buffer
	// 预留常见响应的空间，减少逐桶写入造成的扩容复制；超大来源仍按实际输出增长。
	// 只预留最多 1 MiB，避免根据自定义快照的桶数提前申请过多内存。
	reserve := 2048
	const maxReserve = 1 << 20
	for _, row := range ordered {
		line := len(row.labels) + 128
		lines := len(row.metric.Buckets) + 3
		if line > (maxReserve-reserve)/lines {
			reserve = maxReserve
			break
		}
		reserve += line * lines
	}
	out.Grow(reserve)
	fmt.Fprintln(&out, "# TYPE vivid_observation_events_total counter")
	for _, row := range ordered {
		writeSample(&out, "vivid_observation_events_total", row.labels, row.metric.Count)
	}
	fmt.Fprintln(&out, "# TYPE vivid_observation_duration_seconds histogram")
	for _, row := range ordered {
		m := row.metric
		var cumulative uint64
		var number [32]byte
		for i, n := range m.Buckets {
			cumulative += n
			out.WriteString("vivid_observation_duration_seconds_bucket{")
			out.WriteString(row.labels)
			out.WriteString(",le=\"")
			if i < len(m.Bounds) {
				out.Write(strconv.AppendFloat(number[:0], float64(m.Bounds[i])/1e9, 'g', -1, 64))
			} else {
				out.WriteString("+Inf")
			}
			out.WriteString("\"} ")
			out.Write(strconv.AppendUint(number[:0], cumulative, 10))
			out.WriteByte('\n')
		}
		out.WriteString("vivid_observation_duration_seconds_sum{")
		out.WriteString(row.labels)
		out.WriteString("} ")
		out.Write(strconv.AppendFloat(number[:0], float64(m.DurationSum)/1e9, 'g', -1, 64))
		out.WriteByte('\n')
		writeSample(&out, "vivid_observation_duration_seconds_count", row.labels, m.DurationCount)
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
