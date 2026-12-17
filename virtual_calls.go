package vivid

import "context"

// ErrorVirtualCallStreamClosed 表示调用流已关闭，本次请求没有交给业务处理。
var ErrorVirtualCallStreamClosed = RegisterError(160011, "virtual call stream closed", ErrorRequestRejected)

// VirtualCallStream 按本句柄的接纳顺序串联同一虚拟身份的请求。
// 前一个请求得到业务应答后才发送下一个；结果未知会关闭此流，不自动重发。
// 不同句柄以及普通 Tell/Ask 之间没有顺序保证。
type VirtualCallStream interface {
	// Call 立即返回 Future；ctx 同时限制等待队列、路由及业务应答。
	// 无期限的 ctx 使用系统默认 Ask 超时；满额立即拒绝，不建立额外等待任务。
	Call(ctx context.Context, message Message) Future[Message]
	// Close 取消未发送的请求；已经发出的请求结果未知，不能据此重试。
	Close()
}

// VirtualCallOptions 控制一个逻辑调用流的待处理请求数，包含正在等待应答的请求。
type VirtualCallOptions struct {
	Capacity int // 0 使用 32，范围 1–1024；同系统所有调用流共享 1024 条额度
}
