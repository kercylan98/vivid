package otel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
	"go.opentelemetry.io/otel/trace"
)

func TestTextBridgePreservesContextAndStateOnlyWithinSameTrace(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	header := "00-00000000000000000000000000000001-0000000000000002-01"
	ctx, err := ExtractText(parent, header, "vendor=value,second=two")
	if err != nil {
		t.Fatal(err)
	}
	if !trace.SpanContextFromContext(ctx).IsRemote() {
		t.Fatal("remote boundary lost")
	}
	a, _ := parent.Deadline()
	b, _ := ctx.Deadline()
	if !a.Equal(b) {
		t.Fatal("deadline changed")
	}
	p, s := InjectText(ctx)
	if p != header || s != "vendor=value,second=two" {
		t.Fatalf("round trip: %s %s", p, s)
	}
	source := FromContext(ctx)
	source.SpanID = [8]byte{3}
	_, s = InjectText(ContextWithTrace(ctx, source))
	if s != "vendor=value,second=two" {
		t.Fatal("same trace state lost")
	}
	source.TraceID = [16]byte{9}
	_, s = InjectText(ContextWithTrace(ctx, source))
	if s != "" {
		t.Fatal("unrelated trace inherited vendor state")
	}
	if observability.TraceFromContext(ctx) != FromContext(ctx) {
		t.Fatal("Vivid bridge lost identity")
	}
	cancel()
	if ctx.Err() != context.Canceled {
		t.Fatal("cancellation changed")
	}
}

func TestTextBridgeRejectsInvalidParentAndDiscardsInvalidState(t *testing.T) {
	header := "00-00000000000000000000000000000001-0000000000000002-00"
	for _, bad := range []string{"", strings.ToUpper(header), "00-00000000000000000000000000000000-0000000000000002-01", strings.Repeat("x", MaxTraceParentBytes+1)} {
		// 数字头大写仍相同，使用含大写十六进制字母的明确非法头。
		if bad == header {
			bad = "00-A0000000000000000000000000000001-0000000000000002-01"
		}
		if _, err := ExtractText(context.Background(), bad, ""); err == nil {
			t.Fatal("invalid traceparent accepted")
		}
	}
	for _, bad := range []string{"bad state", "a=1,a=2", strings.Repeat("x", MaxTraceStateBytes+1)} {
		ctx, err := ExtractText(context.Background(), header, bad)
		if err != nil || !FromContext(ctx).IsValid() {
			t.Fatal("bad state rejected good parent")
		}
		_, state := InjectText(ctx)
		if state != "" {
			t.Fatal("bad state retained")
		}
	}
	if p, s := InjectText(context.Background()); p != "" || s != "" {
		t.Fatal("invented headers")
	}
}

func TestExporterMapsOnlyActualLinksAndAttempt(t *testing.T) {
	tracer := &capturingTracer{}
	exporter, _ := NewExporter(tracer)
	link := sourceContext()
	link.SpanID = [8]byte{8}
	e := observability.Event{Context: sourceContext(), At: time.Now(), AttemptID: "attempt-2", LinkCount: 1}
	e.Links[0] = link
	if err := exporter.Export(context.Background(), []observability.Event{e}); err != nil {
		t.Fatal(err)
	}
	links := tracer.spans[0].start.Links()
	if len(links) != 1 || links[0].SpanContext.SpanID() != trace.SpanID(link.SpanID) {
		t.Fatal("actual link lost")
	}
	e.LinkCount = observability.MaxEventLinks + 1
	if err := exporter.Export(context.Background(), []observability.Event{e}); err == nil || len(tracer.spans) != 1 {
		t.Fatal("invalid link batch partly exported")
	}
}
