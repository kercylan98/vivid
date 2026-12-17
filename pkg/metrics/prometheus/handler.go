// Package prometheus 将 Vivid 指标快照导出为 Prometheus text 0.0.4 格式。
package prometheus

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"

	"github.com/kercylan98/vivid/pkg/metrics"
)

type options struct{ namespace string }
type Option func(*options)

// WithNamespace 设置固定指标前缀，默认 vivid；空值表示不加前缀。
func WithNamespace(namespace string) Option {
	return func(o *options) { o.namespace = namespace }
}

type handler struct {
	source metrics.Metrics
	prefix string
}

// NewHandler 创建按需抓取入口，不启动监听、后台轮询或全局登记。
// Histogram 只有完整 Count/Sum，导出为无 quantile 的 summary，不用有限样本估算分位数或桶。
func NewHandler(source metrics.Metrics, configure ...Option) (http.Handler, error) {
	if source == nil {
		return nil, errors.New("prometheus: metrics source is nil")
	}
	value := reflect.ValueOf(source)
	switch value.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Chan, reflect.Slice, reflect.Interface:
		if value.IsNil() {
			return nil, errors.New("prometheus: metrics source is nil")
		}
	}
	o := options{namespace: "vivid"}
	for _, fn := range configure {
		if fn != nil {
			fn(&o)
		}
	}
	prefix := ""
	if o.namespace != "" {
		if !validName(o.namespace) {
			return nil, errors.New("prometheus: invalid namespace")
		}
		prefix = o.namespace + "_"
	}
	return &handler{source: source, prefix: prefix}, nil
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data, err := h.render()
	if err != nil {
		// 不发送半份指标，也不将业务 Snapshot 的 panic 内容暴露到 HTTP。
		http.Error(w, "metrics snapshot cannot be exported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (h *handler) render() (data []byte, err error) {
	defer func() {
		if recover() != nil {
			data, err = nil, errors.New("prometheus: snapshot failed")
		}
	}()
	snapshot := h.source.Snapshot()
	// 保留类型声明与派生样本名，拒绝跨类型重名和 summary 后缀冲突。
	names := make(map[string]bool)
	families := make([]string, 0, len(snapshot.Counters)+len(snapshot.Gauges)+len(snapshot.Histograms))
	kinds := make(map[string]string, cap(families))
	register := func(name, kind string) error {
		full := h.prefix + name
		if name == "" || !validName(full) || names[full] {
			return errors.New("prometheus: invalid or conflicting metric name")
		}
		names[full] = true
		if kind == "summary" {
			for _, suffix := range []string{"_sum", "_count"} {
				if names[full+suffix] {
					return errors.New("prometheus: conflicting summary sample name")
				}
				names[full+suffix] = true
			}
		}
		families = append(families, name)
		kinds[name] = kind
		return nil
	}
	for name := range snapshot.Counters {
		if err := register(name, "counter"); err != nil {
			return nil, err
		}
	}
	for name := range snapshot.Gauges {
		if err := register(name, "gauge"); err != nil {
			return nil, err
		}
	}
	for name := range snapshot.Histograms {
		if err := register(name, "summary"); err != nil {
			return nil, err
		}
	}
	slices.Sort(families)
	var out bytes.Buffer
	for _, name := range families {
		full, kind := h.prefix+name, kinds[name]
		fmt.Fprintf(&out, "# TYPE %s %s\n", full, kind)
		switch kind {
		case "counter":
			fmt.Fprintf(&out, "%s %d\n", full, snapshot.Counters[name])
		case "gauge":
			fmt.Fprintf(&out, "%s %d\n", full, snapshot.Gauges[name])
		case "summary":
			value := snapshot.Histograms[name]
			fmt.Fprintf(&out, "%s_sum %s\n%s_count %d\n", full, strconv.FormatFloat(value.Sum, 'g', -1, 64), full, value.Count)
		}
	}
	return out.Bytes(), nil
}

func validName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == ':' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}
