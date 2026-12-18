package otel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

type capturedSpan struct {
	noop.Span
	name   string
	parent trace.SpanContext
	start  trace.SpanConfig
	end    trace.SpanConfig
	status codes.Code
	ended  bool
}

func (s *capturedSpan) End(options ...trace.SpanEndOption) {
	s.end = trace.NewSpanEndConfig(options...)
	s.ended = true
}
func (s *capturedSpan) SetStatus(code codes.Code, _ string) { s.status = code }

type capturingTracer struct {
	noop.Tracer
	spans []*capturedSpan
}

func (t *capturingTracer) Start(ctx context.Context, name string, options ...trace.SpanStartOption) (context.Context, trace.Span) {
	s := &capturedSpan{name: name, parent: trace.SpanContextFromContext(ctx), start: trace.NewSpanStartConfig(options...)}
	t.spans = append(t.spans, s)
	return ctx, s
}

func sourceContext() observability.TraceContext {
	return observability.TraceContext{TraceID: [16]byte{1, 2, 3}, SpanID: [8]byte{4, 5, 6}, Flags: 1}
}

func TestExporterPreservesSourceAndMeasuresOnlyRecordedStage(t *testing.T) {
	tracer := &capturingTracer{}
	exporter, err := NewExporter(tracer)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1700000000, 0)
	events := []observability.Event{
		{Context: sourceContext(), Kind: observability.KindMessage, Phase: observability.PhaseReturn, Outcome: observability.OutcomeOK, At: at, Duration: 3 * time.Millisecond, RequestID: "request", MessageID: "message"},
		{Context: sourceContext(), Kind: observability.KindRequest, Phase: observability.PhaseTimeout, Outcome: observability.OutcomeTimeout, Reason: observability.ReasonTimeout, At: at},
	}
	if err := exporter.Export(context.Background(), events); err != nil {
		t.Fatal(err)
	}
	if len(tracer.spans) != 2 {
		t.Fatalf("spans=%d", len(tracer.spans))
	}
	stage := tracer.spans[0]
	if !stage.ended || stage.name != "vivid.message.return" || stage.parent.TraceID() != trace.TraceID(sourceContext().TraceID) || stage.parent.SpanID() != trace.SpanID(sourceContext().SpanID) {
		t.Fatalf("source relationship missing: %+v", stage)
	}
	if !stage.start.Timestamp().Equal(at.Add(-3*time.Millisecond)) || !stage.end.Timestamp().Equal(at) {
		t.Fatal("stage timestamps changed")
	}
	if stage.status != codes.Unset {
		t.Fatal("handler returned must not imply business success")
	}
	if tracer.spans[1].status != codes.Error || !tracer.spans[1].start.Timestamp().Equal(at) || !tracer.spans[1].end.Timestamp().Equal(at) {
		t.Fatal("instant timeout fact changed")
	}
	attrs := map[string]string{}
	for _, a := range stage.start.Attributes() {
		attrs[string(a.Key)] = a.Value.AsString()
	}
	if attrs["vivid.source.span_id"] != sourceContext().SpanString() || attrs["vivid.request.id"] != "request" {
		t.Fatal("source ID attributes missing")
	}
}

func TestExporterHonorsSamplingCancellationAndContext(t *testing.T) {
	tracer := &capturingTracer{}
	exporter, _ := NewExporter(tracer)
	unsampled := sourceContext()
	unsampled.Flags = 0
	if err := exporter.Export(context.Background(), []observability.Event{{Context: unsampled}}); err != nil {
		t.Fatal(err)
	}
	if len(tracer.spans) != 0 {
		t.Fatal("unsampled event exported")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := exporter.Export(ctx, []observability.Event{{Context: sourceContext()}}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	converted := ContextWithTrace(ctx, sourceContext())
	if FromContext(converted) != sourceContext() {
		t.Fatal("context ID round trip changed")
	}
	a, _ := ctx.Deadline()
	b, _ := converted.Deadline()
	if !a.Equal(b) {
		t.Fatal("deadline changed")
	}
	if FromContext(context.Background()).IsValid() {
		t.Fatal("invented context")
	}
	if _, err := NewExporter(nil); err == nil {
		t.Fatal("nil tracer accepted")
	}
	var typedNil *capturingTracer
	if _, err := NewExporter(typedNil); err == nil {
		t.Fatal("typed nil tracer accepted")
	}
}

func TestExporterInvalidBatchDoesNotPartiallyExport(t *testing.T) {
	tracer := &capturingTracer{}
	exporter, _ := NewExporter(tracer)
	for _, invalid := range []observability.Event{
		{Context: sourceContext()},
		{Context: sourceContext(), At: time.Now(), Duration: -1},
	} {
		valid := observability.Event{Context: sourceContext(), At: time.Now()}
		if err := exporter.Export(context.Background(), []observability.Event{valid, invalid}); err == nil {
			t.Fatal("invalid batch accepted")
		}
		if len(tracer.spans) != 0 {
			t.Fatal("partial batch exported")
		}
	}
	ctx := observability.ContextWithTrace(context.Background(), sourceContext())
	if FromContext(ctx) != sourceContext() || observability.TraceFromContext(ContextWithTrace(context.Background(), sourceContext())) != sourceContext() {
		t.Fatal("application context bridge lost identity")
	}
}
