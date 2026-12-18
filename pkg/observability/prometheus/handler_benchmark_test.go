package prometheus

import (
	"context"
	"crypto/sha256"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

// 包含真实 Observer 快照、完整文本编码及 HTTP 响应写入；不测网络传输。
func BenchmarkHandlerHTTP(b *testing.B) {
	for _, series := range []int{4, 512} {
		b.Run(strconv.Itoa(series), func(b *testing.B) {
			o, err := observability.New(observability.Options{Mode: observability.Metrics, MaxSeries: 1024})
			if err != nil {
				b.Fatal(err)
			}
			defer o.Close(context.Background())
			kinds := []observability.Kind{observability.KindMessage, observability.KindRequest, observability.KindActor, observability.KindAsync, observability.KindScheduler, observability.KindRemoting, observability.KindVirtual, observability.KindStore}
			phases := []observability.Phase{observability.PhaseSend, observability.PhaseEnqueue, observability.PhaseStart, observability.PhaseReturn, observability.PhaseComplete, observability.PhaseTimeout, observability.PhaseReject, observability.PhaseDiscard}
			outcomes := []observability.Outcome{observability.OutcomePending, observability.OutcomeOK, observability.OutcomeError, observability.OutcomeUnknown, observability.OutcomeRejected, observability.OutcomeCancelled, observability.OutcomeTimeout, observability.OutcomeDiscarded}
			for i := 0; i < series; i++ {
				e := observability.Event{Kind: kinds[i%8], Phase: phases[i/8%8], Outcome: outcomes[i/64%8], Layer: "handler"}
				for _, duration := range []time.Duration{0, time.Microsecond, time.Millisecond, time.Second, 20 * time.Second} {
					e.Duration = duration
					o.Record(e)
				}
			}
			if got := len(o.SnapshotSystem().Metrics); got != series {
				b.Fatalf("series=%d want=%d", got, series)
			}
			h, err := NewHandler(o)
			if err != nil {
				b.Fatal(err)
			}
			request := httptest.NewRequest("GET", "/metrics", nil)
			warmup := httptest.NewRecorder()
			h.ServeHTTP(warmup, request)
			if warmup.Code != 200 {
				b.Fatalf("status=%d body=%s", warmup.Code, warmup.Body.String())
			}
			b.Logf("response_bytes=%d sha256=%x", warmup.Body.Len(), sha256.Sum256(warmup.Body.Bytes()))
			b.SetBytes(int64(warmup.Body.Len()))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				response := httptest.NewRecorder()
				h.ServeHTTP(response, request)
				if response.Code != 200 || response.Body.Len() != warmup.Body.Len() {
					b.Fatalf("incomplete response: status=%d bytes=%d", response.Code, response.Body.Len())
				}
			}
			b.StopTimer()
		})
	}
}
