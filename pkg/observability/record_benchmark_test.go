package observability

import (
	"strconv"
	"testing"
	"time"
)

// 持续使用新身份压满默认索引和缺失记录表，不能用单个请求覆盖隐藏淘汰成本。
func BenchmarkRecordSaturated(b *testing.B) {
	for _, mode := range []Mode{Diagnostics, Trace} {
		name := "diagnostics"
		if mode == Trace {
			name = "trace1pct"
		}
		b.Run(name, func(b *testing.B) {
			o, _ := New(Options{Mode: mode, SampleRate: 0.01, TTL: time.Hour})
			ids := make([]string, 16384)
			for i := range ids {
				ids[i] = strconv.Itoa(i)
			}
			for i := range 12288 {
				o.Record(Event{Context: o.NewContext(TraceContext{}), RequestID: ids[i], Kind: KindMessage, Phase: PhaseReturn, Outcome: OutcomeOK, Duration: time.Microsecond})
			}
			i := 12288
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				o.Record(Event{Context: o.NewContext(TraceContext{}), RequestID: ids[i%len(ids)], Kind: KindMessage, Phase: PhaseReturn, Outcome: OutcomeOK, Duration: time.Microsecond})
				i++
			}
		})
	}
}
