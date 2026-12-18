package actor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/observability"
)

const asyncNodeCapacity = 32768

type asyncMailbox interface{ SetAsyncSuspended(bool) }

// 仅接通已知支持独立续接队列的邮箱，不从单个同名方法推断自定义邮箱的调度语义。
func supportsAsyncMailbox(m vivid.Mailbox) bool {
	switch m := m.(type) {
	case *mailbox.UnboundedMailbox, *mailbox.BoundedMailbox:
		return true
	case *virtualMailbox:
		return supportsAsyncMailbox(m.Mailbox)
	default:
		return false
	}
}

type actorAsync struct {
	owner                                            *Context
	epoch                                            uint64
	mu                                               sync.Mutex
	closed                                           bool
	entries                                          map[*asyncEntry]struct{}
	blocking                                         int
	pressureRunning, pressureReady                   int64
	pressurePublishedRunning, pressurePublishedReady int64
}
type asyncEntry struct {
	owner        *actorAsync
	id           string
	sender       vivid.ActorRef
	continuation vivid.AsyncContinuation
	result       vivid.AsyncResult
	chosen       bool
	consumed     bool
	workerDone   bool
	done         chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	timer        *time.Timer
	future       *future.Future[vivid.Message]
	reply        bool
	observation  *operationObservation
}
type asyncCompletion struct{ entry *asyncEntry }

func (c *Context) Async() vivid.ActorAsync {
	epoch := c.requestEpoch.Load()
	if current := c.asyncState.Load(); current != nil && current.epoch == epoch {
		return current
	}
	next := &actorAsync{owner: c, epoch: epoch, entries: make(map[*asyncEntry]struct{})}
	for {
		old := c.asyncState.Load()
		if old != nil && old.epoch == epoch {
			return old
		}
		if c.asyncState.CompareAndSwap(old, next) {
			return next
		}
	}
}
func (c *Context) asyncBusy() bool {
	a := c.asyncState.Load()
	if a == nil {
		return false
	}
	return a.Stats().Pending > 0
}
func (a *actorAsync) Stats() vivid.AsyncStats {
	a.mu.Lock()
	defer a.mu.Unlock()
	capacity := a.owner.options.AsyncCapacity
	if capacity == 0 {
		capacity = 64
	}
	return vivid.AsyncStats{Pending: len(a.entries), Capacity: capacity}
}

// reserve 在发送请求或启动协程之前预留；结果等待续接期间不归还额度。
func (a *actorAsync) reserve(continuation vivid.AsyncContinuation, task, reply bool) (*asyncEntry, error) {
	c := a.owner
	if c.mailbox == nil {
		return nil, vivid.ErrorAsyncMailboxUnsupported
	}
	if !reply && !supportsAsyncMailbox(c.mailbox) {
		return nil, vivid.ErrorAsyncMailboxUnsupported
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.epoch&1 != 0 || c.requestEpoch.Load() != a.epoch || atomic.LoadInt32(&c.state) != running {
		return nil, vivid.ErrorAsyncClosed
	}
	if c.system.requestsStopped() {
		return nil, vivid.ErrorActorSystemStopped
	}
	capacity := c.options.AsyncCapacity
	if capacity == 0 {
		capacity = 64
	}
	if len(a.entries) >= capacity {
		return nil, vivid.ErrorAsyncOverloaded
	}
	for {
		n := c.system.asyncPending.Load()
		if n >= asyncNodeCapacity {
			return nil, vivid.ErrorAsyncOverloaded
		}
		if c.system.asyncPending.CompareAndSwap(n, n+1) {
			break
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &asyncEntry{owner: a, id: uuid.NewString(), continuation: continuation, done: make(chan struct{}), ctx: ctx, cancel: cancel, workerDone: !task, reply: reply}
	e.observation = c.captureOperationObservation()
	if c.envelop != nil {
		e.sender = c.envelop.Sender()
	}
	a.entries[e] = struct{}{}
	if task && e.observation != nil {
		a.pressureRunning++
	}
	if e.observation != nil {
		c.observationAsyncPending(1)
		a.publishPressureLocked()
	}
	if !reply && c.options.AsyncNonReentrant {
		a.blocking++
		c.mailbox.(asyncMailbox).SetAsyncSuspended(true)
	}
	c.observeOperation(e.observation, observability.KindAsync, observability.PhaseAsyncWait, observability.OutcomePending, observability.ReasonNone, 0)
	return e, nil
}
func (a *actorAsync) Request(recipient vivid.ActorRef, message vivid.Message, continuation vivid.AsyncContinuation, timeout ...time.Duration) (vivid.AsyncRequest, error) {
	if recipient == nil || continuation == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	e, err := a.reserve(continuation, false, false)
	if err != nil {
		return nil, err
	}
	f := a.owner.Ask(recipient, message, timeout...).(*future.Future[vivid.Message])
	a.mu.Lock()
	e.future = f
	chosen, failure := e.chosen, e.result.Error
	a.mu.Unlock()
	if chosen {
		f.Close(failure)
	}
	f.Observe(func(message vivid.Message, err error) { e.finish(message, err) })
	return e, nil
}
func (a *actorAsync) Task(timeout time.Duration, task vivid.AsyncTask, continuation vivid.AsyncContinuation) (vivid.AsyncRequest, error) {
	if timeout <= 0 || task == nil || continuation == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	e, err := a.reserve(continuation, true, false)
	if err != nil {
		return nil, err
	}
	taskCtx, cancelTask := context.WithTimeout(e.ctx, timeout)
	if e.observation != nil {
		taskCtx = observability.ContextWithTrace(taskCtx, e.observation.trace)
	}
	// 以任务 context 的真实截止时间发布超时，任务自身也能区分截止与主动取消。
	stopTimeout := context.AfterFunc(taskCtx, func() {
		if errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
			e.finish(nil, vivid.ErrorFutureTimeout.With(context.DeadlineExceeded))
		}
	})
	go func() {
		defer cancelTask()
		defer stopTimeout()
		defer e.workerExited()
		defer func() {
			if fault := recover(); fault != nil {
				cause, ok := fault.(error)
				if !ok {
					cause = fmt.Errorf("%v", fault)
				}
				e.finish(nil, vivid.ErrorFutureUnexpected.With(cause))
			}
		}()
		if err := taskCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				e.finish(nil, vivid.ErrorFutureTimeout.With(err))
			} else {
				e.finish(nil, err)
			}
			return
		}
		message, err := task(taskCtx)
		stopTimeout()
		if errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
			message = nil
			err = vivid.ErrorFutureTimeout.With(context.DeadlineExceeded)
		}
		e.finish(message, err)
	}()
	return e, nil
}
func (a *actorAsync) DeferReply(timeout ...time.Duration) (vivid.DeferredReply, error) {
	c := a.owner
	if c.envelop == nil || c.envelop.Sender() == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	duration := c.options.DefaultAskTimeout
	if len(timeout) > 0 {
		duration = timeout[0]
	}
	if duration <= 0 {
		return nil, vivid.ErrorIllegalArgument
	}
	e, err := a.reserve(nil, false, true)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if !e.chosen {
		e.timer = time.AfterFunc(duration, func() { e.replyWith(vivid.ErrorFutureTimeout, vivid.ErrorFutureTimeout) })
	}
	a.mu.Unlock()
	return &deferredReply{entry: e}, nil
}
func (e *asyncEntry) ID() string            { return e.id }
func (e *asyncEntry) Done() <-chan struct{} { return e.done }
func (e *asyncEntry) Err() error {
	e.owner.mu.Lock()
	defer e.owner.mu.Unlock()
	return e.result.Error
}
func (e *asyncEntry) Cancel() bool { return e.finish(nil, context.Canceled) }

// selectLocked 选定唯一结果，调用方在锁外通知 Future 和投递邮箱，避免完成回调重入锁。
func (e *asyncEntry) selectLocked(message vivid.Message, err error) bool {
	if e.chosen {
		return false
	}
	e.chosen = true
	if e.observation != nil {
		e.owner.pressureReady++
		e.owner.publishPressureLocked()
	}
	if e.observation != nil {
		e.observation.readyAt = time.Now()
	}
	e.result = vivid.AsyncResult{ID: e.id, Message: message, Error: err}
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	e.cancel()
	close(e.done)
	return true
}
func (e *asyncEntry) releaseLocked() {
	if !e.consumed || !e.workerDone {
		return
	}
	if _, exists := e.owner.entries[e]; exists {
		delete(e.owner.entries, e)
		e.owner.owner.system.asyncPending.Add(-1)
		if e.observation != nil {
			e.owner.owner.observationAsyncPending(-1)
		}
	}
	e.continuation = nil
	e.result.Message = nil
	e.sender = nil
	e.future = nil
}
func (e *asyncEntry) consumeLocked() {
	if e.consumed {
		return
	}
	e.consumed = true
	if e.observation != nil && e.chosen {
		e.owner.pressureReady--
		e.owner.publishPressureLocked()
	}
	if !e.reply && e.owner.owner.options.AsyncNonReentrant {
		e.owner.blocking--
		if e.owner.blocking == 0 {
			e.owner.owner.mailbox.(asyncMailbox).SetAsyncSuspended(false)
		}
	}
	e.releaseLocked()
}
func (e *asyncEntry) finish(message vivid.Message, err error) bool {
	a := e.owner
	a.mu.Lock()
	if !e.selectLocked(message, err) {
		a.mu.Unlock()
		return false
	}
	f := e.future
	queue := !a.closed && a.owner.requestEpoch.Load() == a.epoch && atomic.LoadInt32(&a.owner.state) == running
	if !queue {
		e.consumeLocked()
	}
	a.mu.Unlock()
	e.observeResult(observability.PhaseAsyncReady, err)
	if f != nil {
		f.Close(err)
	}
	if queue {
		envelop := mailbox.NewContinuation(a.owner.ref, a.owner.ref, &asyncCompletion{entry: e})
		if e.observation != nil {
			envelop = &operationEnvelop{Envelop: envelop, observation: e.observation}
		}
		a.owner.mailbox.Enqueue(envelop)
	}
	return true
}
func (e *asyncEntry) workerExited() {
	a := e.owner
	a.mu.Lock()
	defer a.mu.Unlock()
	if !e.workerDone && e.observation != nil {
		a.pressureRunning--
	}
	e.workerDone = true
	e.releaseLocked()
	a.publishPressureLocked()
}
func (c *Context) onAsyncCompletion(completion *asyncCompletion) {
	e := completion.entry
	a := e.owner
	a.mu.Lock()
	if e.consumed {
		a.mu.Unlock()
		return
	}
	valid := a == c.asyncState.Load() && a.epoch == c.requestEpoch.Load() && !a.closed && atomic.LoadInt32(&c.state) == running
	continuation, result, sender := e.continuation, e.result, e.sender
	e.continuation = nil
	e.consumeLocked()
	a.mu.Unlock()
	if !valid || continuation == nil {
		if e.observation != nil {
			c.observeOperation(e.observation, observability.KindAsync, observability.PhaseDiscard, observability.OutcomeDiscarded, observability.ReasonStopped, 0)
		}
		return
	}
	if e.observation != nil {
		c.observeOperation(e.observation, observability.KindAsync, observability.PhaseAsyncResume, observability.OutcomePending, observability.ReasonNone, time.Since(e.observation.readyAt))
	}
	// 原发送者只属于本次续接；不能读取随后普通消息的 Sender。
	c.envelop = mailbox.NewEnvelop(false, sender, c.ref, result)
	c.executeBehaviorWithRecovery(func(ctx vivid.ActorContext) { continuation(ctx, result) })
}
func (e *asyncEntry) abandon(err error) {
	a := e.owner
	a.mu.Lock()
	chosen := e.selectLocked(nil, err)
	f := e.future
	e.continuation = nil
	e.consumeLocked()
	a.mu.Unlock()
	if chosen {
		e.observeResult(observability.PhaseCancel, err)
	}
	if f != nil {
		f.Close(err)
	}
}
func (a *actorAsync) close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	entries := make([]*asyncEntry, 0, len(a.entries))
	for e := range a.entries {
		entries = append(entries, e)
	}
	a.mu.Unlock()
	for _, e := range entries {
		if e.reply {
			e.replyWith(vivid.ErrorActorDeaded, vivid.ErrorAsyncClosed)
		} else {
			e.abandon(vivid.ErrorAsyncClosed)
		}
	}
}

type deferredReply struct{ entry *asyncEntry }

func (r *deferredReply) Done() <-chan struct{}             { return r.entry.done }
func (r *deferredReply) Err() error                        { return r.entry.Err() }
func (r *deferredReply) Reply(message vivid.Message) error { return r.entry.replyWith(message, nil) }
func (e *asyncEntry) replyWith(message vivid.Message, err error) error {
	a := e.owner
	a.mu.Lock()
	if e.chosen {
		a.mu.Unlock()
		return vivid.ErrorAsyncCompleted
	}
	if err == nil && (a.closed || a.epoch != a.owner.requestEpoch.Load()) {
		a.mu.Unlock()
		return vivid.ErrorAsyncClosed
	}
	sender := e.sender
	e.selectLocked(nil, err)
	e.consumeLocked()
	a.mu.Unlock()
	e.observeResult(observability.PhaseReply, err)
	if e.observation != nil {
		return a.owner.system.Context.tellObserved(false, a.owner.ref, sender, message, e.observation.trace, e.observation.requestID, e.observation.messageID)
	}
	return a.owner.system.Context.tellWithSender(false, a.owner.ref, sender, message)
}
