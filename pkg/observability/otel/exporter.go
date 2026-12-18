// Package otel 将已经完成的内核阶段记录适配到应用提供的 OpenTelemetry Tracer。
// 不创建全局 Provider、网络连接或后台任务；导出由 Observer 的有界 worker 驱动。
package otel

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"strconv"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Exporter 为每条已采样事实创建独立的阶段 span。源观测身份作为父上下文和属性保留，
// 新 span ID 由应用的 Tracer 决定；不拼接缺失阶段或推测整条业务操作的起止时间。
type Exporter struct{ tracer trace.Tracer }

func NewExporter(tracer trace.Tracer) (*Exporter, error) {
	if tracer == nil {
		return nil, errors.New("observability/otel: tracer is nil")
	}
	v := reflect.ValueOf(tracer)
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return nil, errors.New("observability/otel: tracer is nil")
	}
	return &Exporter{tracer: tracer}, nil
}

// FromContext 读取当前 OTel 身份，不修改原 Context 的截止时间或取消语义。
// tracestate 不进入内核的固定大小上下文，也不传播任意 baggage。
func FromContext(ctx context.Context) observability.TraceContext {
	if ctx == nil {
		return observability.TraceContext{}
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return observability.TraceFromContext(ctx)
	}
	return observability.TraceContext{TraceID: [16]byte(sc.TraceID()), SpanID: [8]byte(sc.SpanID()), Flags: byte(sc.TraceFlags() & trace.FlagsSampled)}
}

// ContextWithTrace 将已知的 Vivid 身份安装为非记录上下文；不创建 span、deadline 或取消器。
// 它用于显式关联外部调用，不代表该操作已经完成，也不表示远端已经接纳。
func ContextWithTrace(parent context.Context, source observability.TraceContext) context.Context {
	if parent == nil {
		parent = context.Background()
	}
	if !source.IsValid() {
		return parent
	}
	sc := spanContext(source)
	previous := trace.SpanContextFromContext(parent)
	if previous.TraceID() == sc.TraceID() {
		sc = sc.WithTraceState(previous.TraceState())
	}
	return trace.ContextWithSpanContext(observability.ContextWithTrace(parent, source), sc)
}

func spanContext(source observability.TraceContext) trace.SpanContext {
	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID(source.TraceID), SpanID: trace.SpanID(source.SpanID),
		TraceFlags: trace.TraceFlags(source.Flags & 1),
	})
}

func (e *Exporter) Export(ctx context.Context, events []observability.Event) error {
	if ctx == nil {
		return errors.New("observability/otel: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 整批校验后才调用应用 Tracer；坏记录不能造成半批导出。
	for _, event := range events {
		if int(event.LinkCount) > observability.MaxEventLinks {
			return errors.New("observability/otel: too many links")
		}
		for i := 0; i < int(event.LinkCount); i++ {
			if !event.Links[i].IsValid() || event.Links[i].Flags & ^byte(1) != 0 {
				return errors.New("observability/otel: invalid link")
			}
		}
		if !event.Context.IsSampled() {
			continue
		}
		if event.At.IsZero() {
			return errors.New("observability/otel: event timestamp is missing")
		}
		if event.Duration < 0 {
			return errors.New("observability/otel: event duration is negative")
		}
	}
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 诊断模式也可能保留未采样异常，不能绕过源采样决定生成完整 trace。
		if !event.Context.IsSampled() {
			continue
		}
		at := event.At
		attrs := []attribute.KeyValue{
			attribute.String("vivid.system.instance", event.SystemID),
			attribute.String("vivid.kind", string(event.Kind)),
			attribute.String("vivid.phase", string(event.Phase)),
			attribute.String("vivid.outcome", string(event.Outcome)),
			attribute.String("vivid.reason", string(event.Reason)),
			attribute.String("vivid.source.span_id", event.Context.SpanString()),
			attribute.String("vivid.request.id", event.RequestID),
			attribute.String("vivid.message.id", event.MessageID),
			attribute.String("vivid.attempt.id", event.AttemptID),
			attribute.Int64("vivid.links.dropped", int64(event.LinksDropped)),
			attribute.String("vivid.group", hex.EncodeToString(event.Group[:])),
			attribute.String("vivid.generation", strconv.FormatUint(event.Generation, 10)),
			attribute.String("vivid.actor.instance", event.ActorID),
			attribute.String("vivid.actor.path", event.ActorPath),
			attribute.String("vivid.actor.type", event.ActorType),
			attribute.String("vivid.message.type", event.MessageType),
			attribute.String("vivid.peer", event.Peer),
			attribute.String("vivid.layer", event.Layer),
			attribute.Bool("vivid.terminal", event.Terminal),
			attribute.Int64("vivid.value", event.Value),
		}
		parent := event.ParentSpanID
		if parent == [8]byte{} {
			parent = event.Context.ParentSpanID
		}
		if parent != [8]byte{} {
			attrs = append(attrs, attribute.String("vivid.source.parent_span_id", hex.EncodeToString(parent[:])))
		}
		// Duration 表示到 At 为止的本地测量区间；零时长是瞬时事实。
		start := at.Add(-time.Duration(event.Duration))
		links := make([]trace.Link, 0, int(event.LinkCount))
		for i := 0; i < int(event.LinkCount); i++ {
			links = append(links, trace.Link{SpanContext: spanContext(event.Links[i])})
		}
		_, span := e.tracer.Start(ContextWithTrace(ctx, event.Context), "vivid."+string(event.Kind)+"."+string(event.Phase),
			trace.WithTimestamp(start), trace.WithSpanKind(trace.SpanKindInternal), trace.WithAttributes(attrs...), trace.WithLinks(links...))
		func() {
			defer span.End(trace.WithTimestamp(at))
			switch event.Outcome {
			case observability.OutcomeError, observability.OutcomeRejected, observability.OutcomeTimeout:
				span.SetStatus(codes.Error, string(event.Reason))
			}
			// 不把 handler 正常返回推导成业务成功，因此成功事实保持默认 Unset。
		}()
	}
	return nil
}
