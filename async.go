package vivid

import (
	"context"
	"time"
)

// ActorAsync 将请求和任务的续接送回当前 Actor 邮箱；仅在 Actor 回调内发起操作。
// 默认每生命周期共享 64 个名额，节点合计最多 32768；只限制数量，不限制对象或任务内存。
// 保存的入口绑定本次生命周期，重启或终止后失效。异步任务不得访问 ActorContext 或 Actor 可变状态。
type ActorAsync interface {
	Request(recipient ActorRef, message Message, continuation AsyncContinuation, timeout ...time.Duration) (AsyncRequest, error)
	Task(timeout time.Duration, task AsyncTask, continuation AsyncContinuation) (AsyncRequest, error)
	DeferReply(timeout ...time.Duration) (DeferredReply, error)
	Stats() AsyncStats
}

// AsyncContinuation 与普通行为串行执行；ctx.Sender() 是发起操作时的发送者。
// 完成顺序由实际结果决定，ID 用于关联；Actor 收尾或失去虚拟归属后不再执行旧续接。
type AsyncContinuation func(ctx ActorContext, result AsyncResult)

// AsyncTask 在独立协程运行，应响应取消；超时不会强制中断 Go 代码。
type AsyncTask func(context.Context) (Message, error)

type AsyncResult struct {
	ID      string
	Message Message
	Error   error
}

// AsyncRequest 可并发取消；Done 表示结果已选定，续接仍可能等待邮箱调度。
// 取消及超时只结束本地等待，不撤回已发送的请求或业务副作用。
type AsyncRequest interface {
	ID() string
	Cancel() bool
	Done() <-chan struct{}
	Err() error
}

// DeferredReply 捕获当前发送者，可从其他协程完成一次回复；不持久化、不跨 Actor 重启。
// Reply 成功仅表示尝试投递；对方超时、断链或退出仍可能没有收到。
type DeferredReply interface {
	Reply(message Message) error
	Done() <-chan struct{}
	Err() error
}

// AsyncStats 的在途额度包含等待续接的结果、未回复句柄及尚未退出的任务。
type AsyncStats struct {
	Pending  int
	Capacity int
}
