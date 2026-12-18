package observability

import "context"

type traceContextKey struct{}

// ContextWithTrace 将值身份交给异步任务或外部 I/O；不携带消息和 Actor 引用。
// 无效身份写入零值，可显式结束父上下文的传播。
func ContextWithTrace(ctx context.Context, trace TraceContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, traceContextKey{}, cleanTrace(trace))
}

// TraceFromContext 不解析业务值，缺失或无效身份返回零值。
func TraceFromContext(ctx context.Context) TraceContext {
	if ctx == nil {
		return TraceContext{}
	}
	trace, _ := ctx.Value(traceContextKey{}).(TraceContext)
	return cleanTrace(trace)
}

func cleanTrace(trace TraceContext) TraceContext {
	if !trace.IsValid() {
		return TraceContext{}
	}
	trace.Flags &= 1
	return trace
}
