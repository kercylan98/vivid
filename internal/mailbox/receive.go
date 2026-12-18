package mailbox

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
)

// ReceiveBudget 只计远程业务消息从入队到首次回调返回的逻辑额度，不代表业务事务完成。
// 所有目标与通道共享系统额度；同一目标另有额度，满额时不阻塞网络读取。
type ReceiveBudget struct {
	mu                           sync.Mutex
	count, bytes                 int
	capacity, maxBytes           int
	actorCapacity, actorMaxBytes int
	observation                  *observability.Observer
	pressureHead, pressureTail   *receivedEnvelop
}

type receiveQueue struct {
	budget  *ReceiveBudget
	pending map[*receivedEnvelop]struct{}
	bytes   int
}

type receivedEnvelop struct {
	vivid.Envelop
	queue                      *receiveQueue
	bytes                      int
	released                   bool // 由 budget.mu 保护，允许迟到完成与终止清理重复调用
	admittedAt                 time.Time
	pressurePrev, pressureNext *receivedEnvelop
}

type receivedTransfer struct {
	vivid.Envelop
	receipt *receivedEnvelop
}

func (e *receivedEnvelop) UnwrapEnvelop() vivid.Envelop  { return e.Envelop }
func (e *receivedTransfer) UnwrapEnvelop() vivid.Envelop { return e.Envelop }

func NewReceiveBudget(capacity, maxBytes, actorCapacity, actorMaxBytes int, observers ...*observability.Observer) *ReceiveBudget {
	b := &ReceiveBudget{capacity: capacity, maxBytes: maxBytes, actorCapacity: actorCapacity, actorMaxBytes: actorMaxBytes}
	if len(observers) > 0 {
		b.observation = observers[0]
	}
	return b
}

// ReserveReceive 在实际入队前预留；目标关闭后即使持有旧邮箱也不能重新占用额度。
func (m *UnboundedMailbox) ReserveReceive(e vivid.Envelop, size int, b *ReceiveBudget) (vivid.Envelop, error) {
	if e == nil || b == nil || size < 0 {
		return nil, vivid.ErrorIllegalArgument
	}
	q := m.receiving.Load()
	if q == nil {
		created := &receiveQueue{budget: b, pending: make(map[*receivedEnvelop]struct{})}
		m.receiving.CompareAndSwap(nil, created)
		q = m.receiving.Load()
	}
	if q.budget != b {
		return nil, vivid.ErrorIllegalArgument
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if m.receiveClosed.Load() {
		return nil, vivid.ErrorActorDeaded
	}
	if b.count >= b.capacity || size > b.maxBytes-b.bytes || len(q.pending) >= b.actorCapacity || size > b.actorMaxBytes-q.bytes {
		return nil, vivid.ErrorRemotingReceiveOverloaded
	}
	wrapped := &receivedEnvelop{Envelop: e, queue: q, bytes: size}
	q.pending[wrapped] = struct{}{}
	q.bytes += size
	b.count++
	b.bytes += size
	b.pressureAdmittedLocked(wrapped)
	return wrapped, nil
}

func (m *BoundedMailbox) ReserveReceive(e vivid.Envelop, size int, b *ReceiveBudget) (vivid.Envelop, error) {
	return m.inner.ReserveReceive(e, size, b)
}

// ReleaseReceived 在 Actor 回调、拒绝或死亡清理结束后释放，不修改可能被 Stash/死信持有的信封。
func ReleaseReceived(e vivid.Envelop) {
	if received := receiveReceipt(e); received != nil {
		b := received.queue.budget
		b.mu.Lock()
		received.releaseLocked()
		b.mu.Unlock()
	}
}

func (e *receivedEnvelop) releaseLocked() {
	if e.released {
		return
	}
	e.released = true
	delete(e.queue.pending, e)
	e.queue.bytes -= e.bytes
	e.queue.budget.count--
	e.queue.budget.bytes -= e.bytes
	e.queue.budget.pressureReleasedLocked(e)
}

// CloseReceive 只在实例最终清理时调用；重启仍保留原邮箱及其排队额度。
func (m *UnboundedMailbox) CloseReceive() {
	m.receiveClosed.Store(true)
	q := m.receiving.Load()
	if q == nil {
		return
	}
	q.budget.mu.Lock()
	for e := range q.pending {
		e.releaseLocked()
	}
	q.budget.mu.Unlock()
}

func (m *BoundedMailbox) CloseReceive() { m.inner.CloseReceive() }

// ReceiveState 仅保存首次远程接入后的可选状态；本地投递不申请登记或取得额度锁。
type ReceiveState struct {
	receiving     atomic.Pointer[receiveQueue]
	receiveClosed atomic.Bool
}

func receiveReceipt(e vivid.Envelop) *receivedEnvelop {
	for depth := 0; e != nil && depth < maxEnvelopLayers; depth++ {
		switch value := e.(type) {
		case *receivedEnvelop:
			return value
		case *receivedTransfer:
			return value.receipt
		}
		e = unwrapEnvelop(e)
	}
	return nil
}

func IsReceived(e vivid.Envelop) bool { return receiveReceipt(e) != nil }

// TransferReceived 把逻辑路由入口的同一额度转交业务邮箱，不重新申请或提前释放。
func TransferReceived(original, replacement vivid.Envelop) vivid.Envelop {
	if receipt := receiveReceipt(original); receipt != nil {
		return &receivedTransfer{Envelop: replacement, receipt: receipt}
	}
	return replacement
}
