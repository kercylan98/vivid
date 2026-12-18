package mailbox

import (
	"github.com/kercylan98/vivid"
	"sync/atomic"
)

// BoundedMailbox 沿用默认邮箱调度及系统优先级，只为普通消息预留有限额度。
// 额度在处理返回后归还，暂停期间和当前执行中的消息均计算在内。
type BoundedMailbox struct {
	inner    *UnboundedMailbox
	capacity int64
	pending  atomic.Int64
	handler  vivid.EnvelopHandler
	reject   func(vivid.Envelop)
}
type admittedEnvelop struct{ vivid.Envelop }

func (e *admittedEnvelop) UnwrapEnvelop() vivid.Envelop { return e.Envelop }

func NewBoundedMailbox(capacity int, handler vivid.EnvelopHandler, reject func(vivid.Envelop)) *BoundedMailbox {
	if capacity < 1 {
		panic(vivid.ErrorIllegalArgument)
	}
	m := &BoundedMailbox{capacity: int64(capacity), handler: handler, reject: reject}
	m.inner = NewUnboundedMailbox(int64(min(capacity, 256)), m)
	return m
}
func (m *BoundedMailbox) Pause()         { m.inner.Pause() }
func (m *BoundedMailbox) Resume()        { m.inner.Resume() }
func (m *BoundedMailbox) IsPaused() bool { return m.inner.IsPaused() }
func (m *BoundedMailbox) Enqueue(e vivid.Envelop) {
	if err := m.TryEnqueue(e); err != nil && m.reject != nil {
		m.reject(e)
	}
}
func (m *BoundedMailbox) TryEnqueue(e vivid.Envelop) error {
	if e == nil {
		return vivid.ErrorIllegalArgument
	}
	_, closing := e.Message().(*vivid.OnKill)
	if e.System() || closing {
		m.inner.Enqueue(e)
		return nil
	}
	for {
		n := m.pending.Load()
		if n >= m.capacity {
			return vivid.ErrorMailboxOverloaded
		}
		if m.pending.CompareAndSwap(n, n+1) {
			break
		}
	}
	m.inner.Enqueue(&admittedEnvelop{e})
	return nil
}
func (m *BoundedMailbox) HandleEnvelop(e vivid.Envelop) {
	if admitted, ok := e.(*admittedEnvelop); ok {
		defer m.pending.Add(-1)
		m.handler.HandleEnvelop(admitted.Envelop)
		return
	}
	if replacement, ok := consumeAdmission(e, 0); ok {
		defer m.pending.Add(-1)
		m.handler.HandleEnvelop(replacement)
		return
	}
	for wrapped, depth := unwrapEnvelop(e), 1; wrapped != nil && depth < maxEnvelopLayers; wrapped, depth = unwrapEnvelop(wrapped), depth+1 {
		if _, ok := wrapped.(*admittedEnvelop); ok {
			defer m.pending.Add(-1)
			break
		}
	}
	m.handler.HandleEnvelop(e)
}

// 消费过的准入标记不交给 Stash；复制可重建的观测包装，避免重复暂存增长代理链。
func consumeAdmission(e vivid.Envelop, depth int) (vivid.Envelop, bool) {
	if depth >= maxEnvelopLayers || e == nil {
		return e, false
	}
	if admitted, ok := e.(*admittedEnvelop); ok {
		return admitted.Envelop, true
	}
	wrapped, ok := e.(interface {
		UnwrapEnvelop() vivid.Envelop
		WithEnvelop(vivid.Envelop) vivid.Envelop
	})
	if !ok {
		return e, false
	}
	inner, found := consumeAdmission(wrapped.UnwrapEnvelop(), depth+1)
	if !found {
		return e, false
	}
	return wrapped.WithEnvelop(inner), true
}
