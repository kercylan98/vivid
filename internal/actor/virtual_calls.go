package actor

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/virtual"
)

const virtualCallSystemLimit = 1024

type virtualCallStream struct {
	cluster  *cluster
	target   vivid.ActorRef
	capacity int
	mu       sync.Mutex
	queue    []*virtualCall
	active   *virtualCall
	running  bool
	closed   error
}

type virtualCall struct {
	stream   atomic.Pointer[virtualCallStream]
	result   *future.Future[vivid.Message]
	ctx      context.Context
	cancel   context.CancelFunc
	stop     func() bool
	message  vivid.Message
	inner    *future.Future[vivid.Message]
	released bool // 由流锁保护，完成后不再保留消息、上下文或系统额度。
}

func (s *System) VirtualCalls(target vivid.ActorRef, options ...vivid.VirtualCallOptions) (vivid.VirtualCallStream, error) {
	identity, ok := target.(virtual.Identity)
	if !ok || identity == nil || !identity.IsVirtual() {
		return nil, vivid.ErrorIllegalArgument.WithMessage("virtual calls require a Kind.Ref target")
	}
	if _, err := clusterstore.VirtualOwnershipKey(identity.Kind(), identity.Name()); err != nil {
		return nil, vivid.ErrorIllegalArgument.With(err)
	}
	if len(options) > 1 {
		return nil, vivid.ErrorIllegalArgument
	}
	capacity := 32
	if len(options) == 1 && options[0].Capacity != 0 {
		capacity = options[0].Capacity
	}
	if capacity < 1 || capacity > virtualCallSystemLimit {
		return nil, vivid.ErrorIllegalArgument.WithMessage("virtual call capacity must be between 1 and 1024")
	}
	return &virtualCallStream{cluster: &s.cluster, target: target, capacity: capacity}, nil
}

func (s *virtualCallStream) Call(ctx context.Context, message vivid.Message) vivid.Future[vivid.Message] {
	if ctx == nil || !virtual.ValidDeliveryMessage(message) {
		return future.NewFutureFail[vivid.Message](vivid.ErrorRequestRejected.With(vivid.ErrorIllegalArgument))
	}
	if err := ctx.Err(); err != nil {
		return future.NewFutureFail[vivid.Message](vivid.ErrorRequestRejected.With(err))
	}
	s.mu.Lock()
	if s.closed != nil {
		err := s.closed
		s.mu.Unlock()
		return future.NewFutureFail[vivid.Message](err)
	}
	if s.cluster.system.requestsStopped() {
		s.mu.Unlock()
		return future.NewFutureFail[vivid.Message](vivid.ErrorRequestRejected.With(vivid.ErrorActorSystemStopped))
	}
	count := len(s.queue)
	if s.active != nil {
		count++
	}
	if count >= s.capacity || !s.reserve() {
		s.mu.Unlock()
		return future.NewFutureFail[vivid.Message](vivid.ErrorRequestRejected.With(vivid.ErrorVirtualRouteOverloaded))
	}
	if !s.running {
		if err := s.cluster.registerVirtualCalls(s); err != nil {
			s.cluster.virtualCalls.Add(-1)
			s.mu.Unlock()
			return future.NewFutureFail[vivid.Message](vivid.ErrorRequestRejected.With(err))
		}
	}
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		timeout := s.cluster.system.options.DefaultAskTimeout
		if timeout <= 0 {
			timeout = vivid.DefaultAskTimeout
		}
		ctx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	call := &virtualCall{result: future.NewFuture[vivid.Message](s.cluster.system, 0, nil), ctx: ctx, cancel: cancel, message: message}
	call.stream.Store(s)
	s.queue = append(s.queue, call)
	call.stop = context.AfterFunc(ctx, func() { call.Close(ctx.Err()) })
	if !s.running {
		s.running = true
		go s.run()
	}
	s.mu.Unlock()
	return call
}

func (s *virtualCallStream) reserve() bool {
	for {
		count := s.cluster.virtualCalls.Load()
		if count >= virtualCallSystemLimit {
			return false
		}
		if s.cluster.virtualCalls.CompareAndSwap(count, count+1) {
			return true
		}
	}
}

func (c *cluster) registerVirtualCalls(s *virtualCallStream) error {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	if c.callsClosed {
		return vivid.ErrorActorSystemStopped
	}
	if len(c.callStreams) >= virtualCallSystemLimit {
		return vivid.ErrorVirtualRouteOverloaded
	}
	if c.callStreams == nil {
		c.callStreams = make(map[*virtualCallStream]struct{})
	}
	c.callStreams[s] = struct{}{}
	c.callsWorkers.Add(1)
	return nil
}

func (c *cluster) closeVirtualCalls() {
	c.callsMu.Lock()
	c.callsClosed = true
	streams := make([]*virtualCallStream, 0, len(c.callStreams))
	for s := range c.callStreams {
		streams = append(streams, s)
	}
	c.callsMu.Unlock()
	for _, s := range streams {
		s.Close()
	}
}

func (s *virtualCallStream) releaseLocked(call *virtualCall) {
	if call.released {
		return
	}
	call.released = true
	s.cluster.virtualCalls.Add(-1)
	call.stream.Store(nil)
	if call.stop != nil {
		call.stop()
		call.stop = nil
	}
	call.cancel()
	call.ctx, call.cancel, call.message, call.inner = nil, nil, nil, nil
}

func (s *virtualCallStream) run() {
	defer s.cluster.callsWorkers.Done()
	for {
		s.mu.Lock()
		if len(s.queue) == 0 || s.closed != nil {
			s.running = false
			s.queue = nil
			s.cluster.callsMu.Lock()
			delete(s.cluster.callStreams, s)
			s.cluster.callsMu.Unlock()
			s.mu.Unlock()
			return
		}
		call := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.active = call
		ctx, message := call.ctx, call.message
		s.mu.Unlock()
		var value vivid.Message
		var err error
		if err = ctx.Err(); err == nil {
			inner := s.cluster.system.Ask(s.target, message, 0).(*future.Future[vivid.Message])
			s.mu.Lock()
			call.inner = inner
			canceled := call.result.IsCompleted()
			s.mu.Unlock()
			// Close 可能先于 Ask 返回，迟到创建的等待也必须退出。
			if canceled {
				inner.Close(vivid.ErrorRequestOutcomeUnknown.With(context.Canceled))
			}
			value, err = inner.Result()
		} else {
			err = vivid.ErrorRequestRejected.With(err)
		}
		s.mu.Lock()
		s.active = nil
		var rejected []*virtualCall
		if vivid.RequestOutcomeOf(err) == vivid.RequestOutcomeUnknown && s.closed == nil {
			s.closed = vivid.ErrorVirtualCallStreamClosed.WithMessage("previous virtual call outcome is unknown")
			rejected, s.queue = s.queue, nil
			for _, pending := range rejected {
				s.releaseLocked(pending)
			}
		}
		reason := s.closed
		s.releaseLocked(call)
		s.mu.Unlock()
		if err != nil {
			call.result.Close(err)
		} else {
			call.result.EnqueueMessage(value)
		}
		for _, pending := range rejected {
			pending.result.Close(reason)
		}
	}
}

func (s *virtualCallStream) Close() {
	s.close(vivid.ErrorVirtualCallStreamClosed, context.Canceled, nil)
}

func (s *virtualCallStream) close(reason, activeReason error, expected *virtualCall) {
	s.mu.Lock()
	if s.closed != nil || expected != nil && s.active != expected {
		s.mu.Unlock()
		return
	}
	s.closed = reason
	pending, active := s.queue, s.active
	s.queue = nil
	for _, call := range pending {
		s.releaseLocked(call)
	}
	var inner *future.Future[vivid.Message]
	if active != nil {
		inner = active.inner
		if inner != nil && inner.IsCompleted() {
			active = nil // 已发布的应答由消费者返回，不用迟到关闭覆盖。
		}
	}
	s.mu.Unlock()
	for _, call := range pending {
		call.result.Close(reason)
	}
	if active != nil {
		err := vivid.ErrorRequestOutcomeUnknown.With(activeReason)
		active.result.Close(err)
		if inner != nil {
			inner.Close(err)
		}
	}
}

func (c *virtualCall) Close(err error) {
	if err == nil {
		err = context.Canceled
	}
	s := c.stream.Load()
	if s == nil {
		return
	}
	s.mu.Lock()
	if c.released || c.result.IsCompleted() {
		s.mu.Unlock()
		return
	}
	if s.active == c {
		// 已发布的应答优先于迟到取消；无法确定结果时整条流停止，不越过该请求。
		if c.inner != nil && c.inner.IsCompleted() {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.close(vivid.ErrorVirtualCallStreamClosed.WithMessage("active virtual call canceled"), err, c)
		return
	}
	for i, item := range s.queue {
		if item == c {
			copy(s.queue[i:], s.queue[i+1:])
			s.queue[len(s.queue)-1] = nil
			s.queue = s.queue[:len(s.queue)-1]
			s.releaseLocked(c)
			break
		}
	}
	s.mu.Unlock()
	c.result.Close(vivid.ErrorRequestRejected.With(err))
}

func (c *virtualCall) Result() (vivid.Message, error) { return c.result.Result() }
func (c *virtualCall) Wait() error                    { return c.result.Wait() }
func (c *virtualCall) PipeTo(refs vivid.ActorRefs)    { c.result.PipeTo(refs) }
