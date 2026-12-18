package observability

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestContextTracePropagationAndClearing(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics})
	trace := o.NewContext(TraceContext{})
	trace.Flags = 255
	ctx := ContextWithTrace(nil, trace)
	got := TraceFromContext(ctx)
	if got.TraceID != trace.TraceID || got.Flags != 1 {
		t.Fatal("trace identity or flags changed")
	}
	if TraceFromContext(nil).IsValid() || TraceFromContext(context.Background()).IsValid() {
		t.Fatal("empty context acquired trace")
	}
	if TraceFromContext(ContextWithTrace(ctx, TraceContext{})).IsValid() {
		t.Fatal("invalid trace did not clear inheritance")
	}
}

func TestImportantErrorsSurviveOrdinaryTrafficAndRemainBounded(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxEvents: 32, MaxBytes: 8192})
	o.Record(Event{RequestID: "fault", Kind: KindRequest, Phase: PhaseTimeout, Outcome: OutcomeTimeout, Terminal: true})
	for i := range 200 {
		o.Record(Event{Kind: KindMessage, Phase: PhaseStart, RequestID: fmt.Sprint(i)})
	}
	if len(o.ReadEvents(Query{RequestID: "fault"}).Events) != 1 {
		t.Fatal("ordinary traffic evicted reserved fault")
	}
	for i := range 200 {
		o.Record(Event{RequestID: fmt.Sprintf("error-%d", i), Kind: KindRequest, Phase: PhaseReject, Outcome: OutcomeRejected})
	}
	p := o.ReadEvents(Query{Limit: 256})
	for i := 1; i < len(p.Events); i++ {
		if p.Events[i].Sequence <= p.Events[i-1].Sequence {
			t.Fatal("rings were not merged in sequence")
		}
	}
	c := o.SnapshotSystem().Coverage
	if c.BufferItems > 32 || c.BufferBytes > 8192 || c.Evicted == 0 {
		t.Fatalf("fault flood escaped limits: %+v", c)
	}
}

func TestUnsampledErrorIsPartialEvidence(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Trace, SampleRate: 0})
	trace := o.NewContext(TraceContext{})
	o.Record(Event{Context: trace, RequestID: "partial", Kind: KindRequest, Phase: PhaseSend, Outcome: OutcomePending})
	o.Record(Event{Context: trace, RequestID: "partial", Kind: KindRequest, Phase: PhaseTimeout, Outcome: OutcomeTimeout, Terminal: true})
	p := o.ReadEvents(Query{RequestID: "partial"})
	if len(p.Events) != 1 || p.Events[0].Context.IsSampled() || p.Coverage.UnsampledErrors != 1 || p.Coverage.SampledOut != 1 {
		t.Fatalf("partial error coverage lost: %+v", p)
	}
}

func TestTruncatedStringsStayUTF8(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxStringBytes: 4})
	o.Record(Event{Kind: KindMessage, Phase: PhaseStart, MessageType: "中文路径"})
	path := o.ReadEvents(Query{}).Events[0].MessageType
	if !utf8.ValidString(path) || path != "中" {
		t.Fatalf("truncated invalid string: %q", path)
	}
}

func TestHotspotsReadPublishedStateAndExposeUnknownDepth(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics})
	o.UpdateActor(ActorSnapshot{InstanceID: "small", Pending: 1, DepthKnown: true, Lifecycle: "running"})
	o.UpdateActor(ActorSnapshot{InstanceID: "large", Pending: 100, DepthKnown: true, Lifecycle: "running", ProcessingSince: time.Now().Add(-time.Second)})
	o.UpdateActor(ActorSnapshot{InstanceID: "custom", Pending: 1000, DepthKnown: false, Lifecycle: "running", AsyncPending: 12})
	p := o.TopActors(HotspotQuery{Limit: 1})
	if len(p.Actors) != 1 || p.Actors[0].Actor.InstanceID != "large" || p.Unknown != 1 || p.Scanned != 3 {
		t.Fatalf("unknown queue guessed as precise: %+v", p)
	}
	if o.TopActors(HotspotQuery{By: HotspotAsync, Limit: 1}).Actors[0].Actor.InstanceID != "custom" {
		t.Fatal("async hotspot incorrect")
	}
	if o.TopActors(HotspotQuery{By: HotspotProcessing, Limit: 1}).Actors[0].Score < int64(time.Second) {
		t.Fatal("processing duration missing")
	}
	if o.TopActors(HotspotQuery{By: "custom"}).Availability != Unsupported {
		t.Fatal("unsupported hotspot accepted")
	}
}

func TestMetricsConcurrencyKeepsHistogramConsistent(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				o.Record(Event{Kind: KindMessage, Phase: PhaseReturn, Outcome: OutcomeOK, Duration: time.Microsecond})
			}
		})
	}
	wg.Wait()
	s := o.SnapshotSystem()
	if len(s.Metrics) != 1 || s.Metrics[0].Count != 8000 || s.Metrics[0].DurationCount != 8000 {
		t.Fatalf("metric count lost: %+v", s.Metrics)
	}
	var count uint64
	for _, value := range s.Metrics[0].Buckets {
		count += value
	}
	if count != s.Metrics[0].DurationCount {
		t.Fatal("histogram counts do not match")
	}
}
