package otel

import (
	"context"
	"errors"

	"github.com/kercylan98/vivid/pkg/observability"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const MaxTraceParentBytes = 512
const MaxTraceStateBytes = 512

var ErrTraceParent = errors.New("observability/otel: invalid traceparent")

type textCarrier struct{ parent, state string }

func (c *textCarrier) Get(key string) string {
	if key == "traceparent" {
		return c.parent
	}
	if key == "tracestate" {
		return c.state
	}
	return ""
}
func (c *textCarrier) Set(key, value string) {
	if key == "traceparent" {
		c.parent = value
	}
	if key == "tracestate" {
		c.state = value
	}
}
func (*textCarrier) Keys() []string { return []string{"traceparent", "tracestate"} }

// ExtractText 显式读取外部 W3C 头；身份不用于取消、授权或去重。
// 无效或过长 tracestate 按标准忽略，不使合法 traceparent 失效。
// 额外状态仅留在返回的应用 Context，不进入固定内核身份或远程信封。
func ExtractText(parent context.Context, traceparent, tracestate string) (context.Context, error) {
	if parent == nil {
		parent = context.Background()
	}
	if traceparent == "" || len(traceparent) > MaxTraceParentBytes {
		return parent, ErrTraceParent
	}
	if len(tracestate) > MaxTraceStateBytes {
		tracestate = ""
	}
	carrier := &textCarrier{parent: traceparent, state: tracestate}
	// 先从空上下文验证，防止非法输入被原父身份掩盖。
	decoded := propagation.TraceContext{}.Extract(context.Background(), carrier)
	sc := trace.SpanContextFromContext(decoded)
	if !sc.IsValid() {
		return parent, ErrTraceParent
	}
	ctx := trace.ContextWithRemoteSpanContext(parent, sc)
	return observability.ContextWithTrace(ctx, FromContext(ctx)), nil
}

// InjectText 只输出调用方显式提供的 OTel 或 Vivid 身份，不读取全局 Provider。
// 无有效身份时返回空头；过长 tracestate 被省略，不输出任意 baggage。
func InjectText(ctx context.Context) (traceparent, tracestate string) {
	if ctx == nil {
		return "", ""
	}
	if !trace.SpanContextFromContext(ctx).IsValid() {
		ctx = ContextWithTrace(ctx, observability.TraceFromContext(ctx))
	}
	carrier := &textCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	if len(carrier.state) > MaxTraceStateBytes {
		carrier.state = ""
	}
	return carrier.parent, carrier.state
}
