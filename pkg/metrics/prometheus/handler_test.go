package prometheus_test

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/kercylan98/vivid/pkg/metrics/prometheus"
	"github.com/kercylan98/vivid/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func scrape(handler http.Handler, method string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(method, "/metrics", nil))
	return w
}

func TestPrometheus_FullStatisticsAndStableFormat(t *testing.T) {
	m := metrics.NewDefaultMetrics()
	m.Counter("requests_total").Add(7)
	m.Gauge("pending").Set(-2)
	h := m.Histogram("duration_seconds")
	for range 1200 {
		h.Observe(1)
	}
	handler, err := prometheus.NewHandler(m)
	require.NoError(t, err)
	w := scrape(handler, http.MethodGet)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "text/plain; version=0.0.4; charset=utf-8", w.Header().Get("Content-Type"))
	require.Equal(t, "# TYPE vivid_duration_seconds summary\nvivid_duration_seconds_sum 1200\nvivid_duration_seconds_count 1200\n# TYPE vivid_pending gauge\nvivid_pending -2\n# TYPE vivid_requests_total counter\nvivid_requests_total 7\n", w.Body.String())
	require.Equal(t, w.Body.String(), scrape(handler, http.MethodGet).Body.String())
	head := scrape(handler, http.MethodHead)
	require.Equal(t, http.StatusOK, head.Code)
	require.Equal(t, w.Header().Get("Content-Length"), head.Header().Get("Content-Length"))
	require.Empty(t, head.Body.String())
	require.Equal(t, http.StatusMethodNotAllowed, scrape(handler, http.MethodPost).Code)
}

func TestPrometheus_InvalidNamesAndCollisions(t *testing.T) {
	for _, kind := range []string{"name", "type", "summary suffix", "summary family"} {
		t.Run(kind, func(t *testing.T) {
			m := metrics.NewDefaultMetrics()
			switch kind {
			case "name":
				m.Counter("bad\nname").Inc()
			case "type":
				m.Counter("same").Inc()
				m.Gauge("same").Inc()
			case "summary suffix":
				m.Histogram("duration").Observe(1)
				m.Gauge("duration_count").Inc()
			case "summary family":
				m.Histogram("duration").Observe(1)
				m.Histogram("duration_sum").Observe(1)
			}
			handler, err := prometheus.NewHandler(m)
			require.NoError(t, err)
			w := scrape(handler, http.MethodGet)
			require.Equal(t, http.StatusInternalServerError, w.Code)
			require.NotContains(t, w.Body.String(), "# TYPE")
		})
	}
}

type panicMetrics struct{ metrics.Metrics }

func (*panicMetrics) Snapshot() metrics.MetricsSnapshot { panic("private diagnostic") }

func TestPrometheus_ConfigurationAndPanic(t *testing.T) {
	_, err := prometheus.NewHandler(nil)
	require.Error(t, err)
	var missing *panicMetrics
	_, err = prometheus.NewHandler(missing)
	require.Error(t, err)
	m := metrics.NewDefaultMetrics()
	_, err = prometheus.NewHandler(m, prometheus.WithNamespace("bad space"))
	require.Error(t, err)
	m.Gauge("pending").Set(1)
	first, err := prometheus.NewHandler(m, prometheus.WithNamespace(""))
	require.NoError(t, err)
	second, err := prometheus.NewHandler(m, prometheus.WithNamespace("service"), nil)
	require.NoError(t, err)
	require.Contains(t, scrape(first, http.MethodGet).Body.String(), "\npending 1\n")
	require.Contains(t, scrape(second, http.MethodGet).Body.String(), "\nservice_pending 1\n")
	handler, err := prometheus.NewHandler(new(panicMetrics))
	require.NoError(t, err)
	w := scrape(handler, http.MethodGet)
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.NotContains(t, w.Body.String(), "private diagnostic")
	m.Histogram("infinite").Observe(math.Inf(1))
	require.Contains(t, scrape(first, http.MethodGet).Body.String(), "infinite_sum +Inf")
}

func TestPrometheus_ActorMetricsThroughHTTP(t *testing.T) {
	m := metrics.NewDefaultMetrics()
	k := testkit.New(t, vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(m))
	p := k.NewProbe()
	worker := k.Spawn(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(string); ok {
			ctx.Reply(value)
		}
	}))
	p.Send(worker, "ping")
	p.ExpectMessage("ping")
	require.Eventually(t, func() bool { return m.Snapshot().CounterOrZero(metrics.SpawnedActorTotalCounter) > 0 }, time.Second, time.Millisecond)
	handler, err := prometheus.NewHandler(m)
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	defer server.Close()
	response, err := server.Client().Get(server.URL)
	require.NoError(t, err)
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Contains(t, string(data), "# TYPE vivid_spawned_actor_total counter\n")
	require.Contains(t, string(data), "# TYPE vivid_messages_processed_total counter\n")
}

func TestPrometheus_ConcurrentUpdatesAndScrapes(t *testing.T) {
	m := metrics.NewDefaultMetrics()
	c, g, h := m.Counter("events_total"), m.Gauge("active"), m.Histogram("duration_seconds")
	handler, err := prometheus.NewHandler(m)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				c.Inc()
				g.Inc()
				h.Observe(1)
				w := scrape(handler, http.MethodGet)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "vivid_duration_seconds_count ") {
					t.Error("concurrent scrape failed")
				}
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 400, m.Snapshot().CounterOrZero("events_total"))
}
