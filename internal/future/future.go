package future

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
)

var (
	_ vivid.Future[vivid.Message] = (*Future[vivid.Message])(nil)
	_ vivid.Mailbox               = (*Future[vivid.Message])(nil)
)

// MessageSender 只允许后台转发消息；运行时可传入已经捕获因果身份的值代理。
type MessageSender interface {
	Tell(vivid.ActorRef, vivid.Message)
}

func NewFuture[T vivid.Message](liaison MessageSender, timeout time.Duration, closer func()) *Future[T] {
	future := &Future[T]{
		done:    make(chan struct{}),
		liaison: liaison,
		closer:  closer,
	}

	if timeout > 0 {
		future.timer.Store(time.AfterFunc(timeout, func() {
			future.Close(vivid.ErrorFutureTimeout.WithMessage(timeout.String()))
		}))
	}

	return future
}

// NewFutureFail 直接创建失败状态的 Future，用于快速返回错误结果。
func NewFutureFail[T vivid.Message](err error) *Future[T] {
	future := &Future[T]{
		done: make(chan struct{}),
	}
	future.Close(err)
	return future
}

type Future[T vivid.Message] struct {
	done       chan struct{}              // 用于通知 future 完成
	timer      atomic.Pointer[time.Timer] // 超时定时器
	closed     atomic.Bool                // 是否已关闭
	err        error                      // 完成时的错误
	message    T                          // 完成时的消息
	liaison    MessageSender              // 构造时固定的后台转发入口
	closer     func()                     // Future 关闭时的回调函数
	mu         sync.Mutex                 // 保护 forwarders 的并发读写
	observers  []func(T, error)           // 仅内部登记，不执行用户续接
	forwarders vivid.ActorRefs            // 需要转发的 ActorRefs
}

func (f *Future[T]) Pause() {
	// Future 不考虑暂停
}

func (f *Future[T]) Resume() {
	// Future 不考虑恢复
}

func (f *Future[T]) IsPaused() bool {
	return false
}

// Enqueue 实现 Mailbox 的入列接口，用于 Future 接收消息响应
func (f *Future[T]) Enqueue(envelop vivid.Envelop) {
	f.close(envelop.Message())
}

func (f *Future[T]) EnqueueMessage(message T) {
	f.close(message)
}

func (f *Future[T]) Close(err error) {
	f.close(err)
}

// IsCompleted 报告结果是否已发布，不等待完成回调。
func (f *Future[T]) IsCompleted() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// Done 供内部异步投递观察请求结束，不等待业务应答或注册额外回调。
func (f *Future[T]) Done() <-chan struct{} { return f.done }

func (f *Future[T]) PipeTo(forwarders vivid.ActorRefs) {
	if len(forwarders) == 0 {
		return
	}
	f.mu.Lock()
	// closed 仅表示某个完成方已取得写入权；done 关闭后结果才可读取。
	select {
	case <-f.done:
		f.mu.Unlock()
		f.tellForwarders(forwarders, f.message, f.err)
		return
	default:
	}
	f.forwarders = append(f.forwarders, forwarders...).Unique()
	f.mu.Unlock()
}

// tellForwarders 向指定 refs 投递结果（*vivid.PipeResult），仅包含消息与错误，可跨网络序列化；liaison 为 nil 时跳过。
func (f *Future[T]) tellForwarders(refs vivid.ActorRefs, msg T, err error) {
	if f.liaison == nil {
		return
	}
	pipeResult := &vivid.PipeResult{
		Message: msg,
		Error:   err,
	}
	for _, ref := range refs {
		f.liaison.Tell(ref, pipeResult)
	}
}

// Observe 在结果发布后执行内部通知；业务回调必须另行送入 Actor 邮箱。
func (f *Future[T]) Observe(fn func(T, error)) {
	f.mu.Lock()
	select {
	case <-f.done:
		f.mu.Unlock()
		fn(f.message, f.err)
	default:
		f.observers = append(f.observers, fn)
		f.mu.Unlock()
	}
}

func (f *Future[T]) close(v any) {
	if !f.closed.CompareAndSwap(false, true) {
		return
	}
	switch val := v.(type) {
	case error:
		f.err = val
	case T:
		f.message = val
	case nil:
	default:
		f.err = fmt.Errorf("%w, expected %T, got %T", vivid.ErrorFutureMessageTypeMismatch, f.message, val)
	}
	close(f.done)
	if timer := f.timer.Load(); timer != nil {
		timer.Stop()
	}
	if f.closer != nil {
		f.closer()
	}

	f.mu.Lock()
	toSend := f.forwarders
	observers := f.observers
	f.observers = nil
	f.forwarders = nil
	f.mu.Unlock()
	f.tellForwarders(toSend, f.message, f.err)
	for _, fn := range observers {
		fn(f.message, f.err)
	}
}

func (f *Future[T]) Result() (T, error) {
	<-f.done
	return f.message, f.err
}

func (f *Future[T]) Wait() error {
	<-f.done
	return f.err
}
