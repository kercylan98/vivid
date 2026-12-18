package prometheus

import (
	"context"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

func TestMailboxAndHandlerMetricsKeepSeparateLayers(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Metrics})
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close(context.Background())
	for _, item := range []struct {
		layer    string
		duration time.Duration
	}{{"mailbox", time.Millisecond}, {"handler", 10 * time.Millisecond}, {"private-user-id", time.Second}} {
		observer.Record(observability.Event{Kind: observability.KindMessage, Phase: observability.PhaseReturn, Layer: item.layer, Outcome: observability.OutcomeOK, Duration: item.duration})
	}
	h, err := NewHandler(observer)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	for _, part := range []string{
		`vivid_observation_duration_seconds_sum{kind="message",phase="return",layer="mailbox",outcome="ok",reason=""} 0.001`,
		`vivid_observation_duration_seconds_sum{kind="message",phase="return",layer="handler",outcome="ok",reason=""} 0.01`,
		`vivid_observation_duration_seconds_sum{kind="message",phase="return",layer="other",outcome="ok",reason=""} 1`,
	} {
		if !strings.Contains(w.Body.String(), part) {
			t.Fatalf("separate duration missing: %s\n%s", part, w.Body.String())
		}
	}
	if strings.Contains(w.Body.String(), "private-user-id") {
		t.Fatal("unbounded identity leaked into metric labels")
	}
}

func TestCustomSourceLayerIsNormalizedBeforeDuplicateValidation(t *testing.T) {
	s := &source{snapshot: observability.Snapshot{Metrics: []observability.MetricSnapshot{{Layer: "private-id", Count: 1, Buckets: []uint64{0}}}}}
	h, _ := NewHandler(s)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "private-id") || !strings.Contains(w.Body.String(), `layer="other"`) {
		t.Fatalf("custom layer escaped normalization: %d %s", w.Code, w.Body.String())
	}
	s.snapshot.Metrics = append(s.snapshot.Metrics, observability.MetricSnapshot{Layer: "another-id", Count: 1, Buckets: []uint64{0}})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 500 {
		t.Fatal("normalized duplicate series emitted")
	}
}

type source struct {
	snapshot observability.Snapshot
	panic    bool
}

func (s *source) SnapshotSystem() observability.Snapshot {
	if s.panic {
		panic("private secret")
	}
	return s.snapshot
}

func TestActualBucketsAndCoverage(t *testing.T) {
	s := &source{snapshot: observability.Snapshot{Metrics: []observability.MetricSnapshot{{Kind: observability.KindMessage, Phase: observability.PhaseReturn, Outcome: observability.OutcomeOK, Count: 5, DurationCount: 4, DurationSum: 11000000, Bounds: []int64{1000000, 5000000}, Buckets: []uint64{1, 2, 1}}}, Coverage: observability.Coverage{Dropped: 3, SampledOut: 7, ExportErrors: 2}}}
	h, err := NewHandler(s)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, part := range []string{
		`# TYPE vivid_observation_duration_seconds histogram`,
		`le="0.001"} 1`, `le="0.005"} 3`, `le="+Inf"} 4`,
		`vivid_observation_duration_seconds_sum{kind="message",phase="return",layer="",outcome="ok",reason=""} 0.011`,
		`vivid_observation_dropped_total 3`, `vivid_observation_sampled_out_total 7`,
	} {
		if !strings.Contains(body, part) {
			t.Fatalf("missing %s\n%s", part, body)
		}
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("HEAD", "/metrics", nil))
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") == "0" {
		t.Fatal("HEAD behavior changed")
	}
}

func TestInvalidOrPanickingSourceNeverReturnsPartialMetrics(t *testing.T) {
	for _, s := range []*source{
		{panic: true},
		{snapshot: observability.Snapshot{Metrics: []observability.MetricSnapshot{{Count: 1, DurationCount: 4, Bounds: []int64{1}, Buckets: []uint64{1, 2}}}}},
		{snapshot: observability.Snapshot{Metrics: []observability.MetricSnapshot{{Count: 1, Buckets: []uint64{0}}, {Count: 2, Buckets: []uint64{0}}}}},
	} {
		h, _ := NewHandler(s)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if w.Code != 500 || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "vivid_observation_events_total") {
			t.Fatalf("partial/private response: %d %s", w.Code, w.Body.String())
		}
	}
	var nilSource *source
	if _, err := NewHandler(nilSource); err == nil {
		t.Fatal("typed nil accepted")
	}
	h, _ := NewHandler(&source{})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/metrics", nil))
	if w.Code != 405 {
		t.Fatal(w.Code)
	}
}

func TestHTTPExportEscapesLabelsAndKeepsSourceOrder(t *testing.T) {
	first := observability.MetricSnapshot{Kind: "z\"\\\n", Phase: "return", Layer: "handler", Outcome: "ok", Reason: "a\n\\\"", Count: math.MaxUint64, DurationCount: 1, DurationSum: math.MaxInt64, DurationMax: math.MaxInt64, Bounds: []int64{0, math.MaxInt64}, Buckets: []uint64{0, 1, 0}}
	second := observability.MetricSnapshot{Kind: "a", Phase: "send", Count: 1, Buckets: []uint64{0}}
	s := &source{snapshot: observability.Snapshot{Metrics: []observability.MetricSnapshot{first, second}}}
	h, err := NewHandler(s)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	wantPrefix := "# TYPE vivid_observation_events_total counter\n" +
		"vivid_observation_events_total{kind=\"a\",phase=\"send\",layer=\"\",outcome=\"\",reason=\"\"} 1\n" +
		`vivid_observation_events_total{kind="z\"\\\n",phase="return",layer="handler",outcome="ok",reason="a\n\\\""} 18446744073709551615` + "\n"
	if !strings.HasPrefix(body, wantPrefix) {
		t.Fatalf("escaped/sorted series changed:\n%s", body)
	}
	for _, part := range []string{`,le="0"} 0`, `,le="9.223372036854776e+09"} 1`, `,le="+Inf"} 1`, `reason="a\n\\\""} 9.223372036854776e+09`} {
		if !strings.Contains(body, part) {
			t.Fatalf("missing numeric/escaped sample %q:\n%s", part, body)
		}
	}
	if s.snapshot.Metrics[0].Kind != first.Kind || s.snapshot.Metrics[1].Kind != second.Kind {
		t.Fatal("source order changed")
	}
	head := httptest.NewRecorder()
	h.ServeHTTP(head, httptest.NewRequest("HEAD", "/metrics", nil))
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != w.Header().Get("Content-Length") {
		t.Fatal("HEAD differs from GET representation")
	}
}

func TestInvalidHistogramVariantsNeverReturnPartialMetrics(t *testing.T) {
	for name, metric := range map[string]observability.MetricSnapshot{
		"negative_sum":    {DurationSum: -1, Buckets: []uint64{0}},
		"negative_max":    {DurationMax: -1, Buckets: []uint64{0}},
		"negative_bound":  {Bounds: []int64{-1}, Buckets: []uint64{0, 0}},
		"duplicate_bound": {Bounds: []int64{1, 1}, Buckets: []uint64{0, 0, 0}},
		"overflow":        {Bounds: []int64{1}, Buckets: []uint64{math.MaxUint64, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := NewHandler(&source{snapshot: observability.Snapshot{Metrics: []observability.MetricSnapshot{metric}}})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			if w.Code != 500 || strings.Contains(w.Body.String(), "vivid_observation_events_total") {
				t.Fatalf("partial response: status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}
