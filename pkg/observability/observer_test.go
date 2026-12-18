package observability

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestObserver(t *testing.T, options Options) *Observer {
	t.Helper()
	o, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = o.Close(ctx)
	})
	return o
}

func TestDisabledObserverDoesNotRecord(t *testing.T) {
	for _, o := range []*Observer{nil, newTestObserver(t, Options{})} {
		o.Record(Event{Kind: KindMessage, Phase: PhaseSend})
		o.UpdateActor(ActorSnapshot{InstanceID: "one"})
		if o.Enabled() || o.NewContext(TraceContext{}).IsValid() {
			t.Fatal("disabled observer acquired identity")
		}
		if o.SnapshotSystem().Availability != Disabled || o.ReadEvents(Query{}).Availability != Disabled {
			t.Fatal("disabled data reported available")
		}
	}
}

func TestTraceContextSamplingAndIdentity(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Trace, SampleRate: 1})
	a := o.NewContext(TraceContext{})
	b := o.NewContext(a)
	if !a.IsSampled() || !b.IsSampled() || a.TraceID != b.TraceID || a.SpanID == b.SpanID || b.ParentSpanID != a.SpanID {
		t.Fatalf("invalid child context: %+v %+v", a, b)
	}
	other := newTestObserver(t, Options{Mode: Trace, SampleRate: 0})
	u := other.NewContext(TraceContext{})
	if u.IsSampled() || !u.IsValid() {
		t.Fatal("unsampled trace has wrong identity")
	}
	child := o.NewContext(u)
	if child.IsSampled() {
		t.Fatal("child overrode remote sampling decision")
	}
}

func TestEventRingBoundsAndCopy(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxEvents: 3, MaxBytes: 1500, MaxStringBytes: 16})
	for i := range 8 {
		o.Record(Event{Kind: KindRequest, Phase: PhaseSend, Outcome: OutcomePending, RequestID: string(rune('a' + i)), MessageType: strings.Repeat("p", 2048)})
	}
	p := o.ReadEvents(Query{Cursor: 1, Limit: 1})
	if p.Availability != Evicted || !p.Truncated || len(p.Events) != 1 {
		t.Fatalf("missing eviction/page information: %+v", p)
	}
	s := o.SnapshotSystem()
	if s.Coverage.BufferItems > 3 || s.Coverage.BufferBytes > 1500 || s.Coverage.Evicted == 0 {
		t.Fatalf("limits failed: %+v", s.Coverage)
	}
	if len(p.Events[0].MessageType) != 16 {
		t.Fatal("large string retained")
	}
	p.Events[0].ActorPath = "mutated"
	if o.ReadEvents(Query{}).Events[0].ActorPath == "mutated" {
		t.Fatal("query shares mutable record")
	}
}

func TestRequestTimeoutPreservesCallerOutcome(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics})
	o.Record(Event{RequestID: "request", Kind: KindRequest, Phase: PhaseSend, Outcome: OutcomePending})
	o.Record(Event{RequestID: "request", Kind: KindRequest, Phase: PhaseTimeout, Outcome: OutcomeTimeout, Terminal: true})
	o.Record(Event{RequestID: "request", Kind: KindRequest, Phase: PhaseReply, Outcome: OutcomeLate})
	p := o.FindRequests(Query{RequestID: "request"})
	if len(p.Requests) != 1 || p.Requests[0].Outcome != OutcomeTimeout || p.Requests[0].Phase != PhaseTimeout {
		t.Fatalf("late response rewrote caller outcome: %+v", p)
	}
	if len(o.ReadEvents(Query{RequestID: "request"}).Events) != 3 {
		t.Fatal("late evidence was lost")
	}
}

func TestUnsampledAndExpiredRequestsAreExplicit(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Trace, SampleRate: 0, TTL: time.Millisecond})
	o.Record(Event{Context: o.NewContext(TraceContext{}), RequestID: "unrecorded", Kind: KindRequest, Phase: PhaseSend})
	if o.FindRequests(Query{RequestID: "unrecorded"}).Availability != NotSampled {
		t.Fatal("unsampled request reported absent")
	}
	if o.SnapshotSystem().Coverage.SampledOut != 1 {
		t.Fatal("sampling coverage lost")
	}
	time.Sleep(2 * time.Millisecond)
	if o.FindRequests(Query{RequestID: "unrecorded"}).Availability != Stale {
		t.Fatal("expired request reported absent")
	}
}

func TestActorInstanceIsolationAndCapacity(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxActors: 1})
	o.UpdateActor(ActorSnapshot{InstanceID: "old", Path: "/worker", Epoch: 1, Lifecycle: "stopped"})
	o.UpdateActor(ActorSnapshot{InstanceID: "new", Path: "/worker", Epoch: 2, Lifecycle: "running", CurrentMessage: "blocked", DepthKnown: false})
	if _, a := o.InspectActor("old"); a != Evicted {
		t.Fatal("old instance not identified as evicted")
	}
	s, a := o.InspectActor("/worker")
	if a != Available || s.InstanceID != "new" || s.Epoch != 2 || s.DepthKnown {
		t.Fatalf("instance state conflated: %+v %s", s, a)
	}
	s.CurrentMessage = "changed"
	current, _ := o.InspectActor("new")
	if current.CurrentMessage != "blocked" {
		t.Fatal("read mutates actor state")
	}
}

func TestRealHistogramAndSeriesLimit(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics, MaxSeries: 2, DurationBounds: []time.Duration{time.Microsecond, 10 * time.Microsecond}})
	for _, duration := range []time.Duration{time.Microsecond, 2 * time.Microsecond, 11 * time.Microsecond} {
		o.Record(Event{Kind: KindRequest, Phase: PhaseComplete, Outcome: OutcomeOK, Duration: duration})
	}
	for _, reason := range []Reason{ReasonCapacity, ReasonCodec, ReasonTransport} {
		o.Record(Event{Kind: KindMessage, Phase: PhaseReject, Reason: reason})
	}
	s := o.SnapshotSystem()
	if len(s.Metrics) != 2 || s.Coverage.SeriesOverflow != 3 {
		t.Fatalf("series unbounded: %+v", s)
	}
	var m MetricSnapshot
	for _, v := range s.Metrics {
		if v.Phase == PhaseComplete {
			m = v
		}
	}
	if m.Count != 3 || m.DurationCount != 3 || m.DurationSum != 14000 || m.DurationMax != 11000 || len(m.Buckets) != 3 {
		t.Fatalf("bad histogram: %+v", m)
	}
	for _, n := range m.Buckets {
		if n != 1 {
			t.Fatal("not measured buckets")
		}
	}
	m.Buckets[0] = 100
	for _, v := range o.SnapshotSystem().Metrics {
		if v.Phase == PhaseComplete && v.Buckets[0] != 1 {
			t.Fatal("shared histogram storage")
		}
	}
	if len(o.ReadEvents(Query{}).Events) != 0 {
		t.Fatal("metrics-only retained traces")
	}
}

type exporterFunc func(context.Context, []Event) error

func (f exporterFunc) Export(c context.Context, e []Event) error { return f(c, e) }

func TestSlowExporterCannotBlockProductionOrCloseBudget(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	o := newTestObserver(t, Options{Mode: Diagnostics, ExportQueue: 1, MaxEvents: 4, Exporters: []Exporter{exporterFunc(func(context.Context, []Event) error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	})}})
	o.Record(Event{Kind: KindMessage, Phase: PhaseSend})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("export did not start")
	}
	finished := make(chan struct{})
	go func() {
		for range 1000 {
			o.Record(Event{Kind: KindMessage, Phase: PhaseSend})
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("producer blocked behind exporter")
	}
	if o.SnapshotSystem().Coverage.ExportDropped == 0 {
		t.Fatal("export queue silently lost overflow")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	err := o.Close(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("close ignored unfinished export: %v", err)
	}
	close(release)
	select {
	case <-o.export.done:
	case <-time.After(time.Second):
		t.Fatal("export worker did not exit after release")
	}
}

func TestExporterPanicIsContainedAndFlushOrdersRecords(t *testing.T) {
	var mu sync.Mutex
	var received []Event
	o := newTestObserver(t, Options{Mode: Diagnostics, Exporters: []Exporter{
		exporterFunc(func(context.Context, []Event) error { panic("private") }),
		exporterFunc(func(_ context.Context, e []Event) error {
			mu.Lock()
			defer mu.Unlock()
			received = append(received, e...)
			return nil
		}),
	}})
	for range 20 {
		o.Record(Event{Kind: KindRequest, Phase: PhaseSend})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := o.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	n := len(received)
	mu.Unlock()
	if n != 20 || o.SnapshotSystem().Coverage.ExportErrors == 0 {
		t.Fatalf("records or panic diagnostics lost: %d", n)
	}
}

func TestConcurrentRecordQueryAndBoundedIndexes(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxEvents: 32, MaxRequests: 16, MaxActors: 8})
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				id := string(rune('a'+worker)) + string(rune(i+128))
				o.Record(Event{RequestID: id, Kind: KindRequest, Phase: PhaseComplete, Outcome: OutcomeOK, Terminal: true})
				o.UpdateActor(ActorSnapshot{InstanceID: id, Path: "/test", Lifecycle: "running"})
				_ = o.SnapshotSystem()
				_ = o.ReadEvents(Query{Limit: 1})
			}
		}()
	}
	wg.Wait()
	s := o.SnapshotSystem()
	if s.Coverage.Recorded != 400 || len(s.Requests) > 16 || len(s.Actors) > 8 || s.Coverage.BufferItems > 32 {
		t.Fatalf("concurrent bounds/counters failed: %+v", s.Coverage)
	}
	var json bytes.Buffer
	if err := o.WriteJSON(&json); err != nil || !strings.Contains(json.String(), `"systemId"`) {
		t.Fatal("JSON export failed")
	}
}

func TestInvalidOptions(t *testing.T) {
	for _, options := range []Options{{Mode: 99}, {SampleRate: -1}, {SampleRate: 2}, {MaxEvents: -1}, {MaxBytes: -1}, {TTL: -time.Second}, {DurationBounds: []time.Duration{time.Second, time.Millisecond}}} {
		if _, err := New(options); !errors.Is(err, ErrOptions) {
			t.Fatalf("invalid options accepted: %+v", options)
		}
	}
}

func BenchmarkObserverOff(b *testing.B) {
	var o *Observer
	e := Event{Kind: KindMessage, Phase: PhaseSend}
	b.ReportAllocs()
	for b.Loop() {
		o.Record(e)
	}
}

func BenchmarkObserverMetrics(b *testing.B) {
	o, _ := New(Options{Mode: Metrics})
	e := Event{Kind: KindMessage, Phase: PhaseReturn, Outcome: OutcomeOK, Duration: time.Microsecond}
	b.ReportAllocs()
	for b.Loop() {
		o.Record(e)
	}
}
