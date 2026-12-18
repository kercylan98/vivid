package mailbox

import "github.com/kercylan98/vivid"

// QueueObserver 在入队和回调边界采集元数据，不得阻塞、panic 或修改消息语义。
// Enqueued 可返回只代理原信封方法的包装，包装需实现 UnwrapEnvelop。
type QueueObserver interface {
	Enqueued(vivid.Envelop) vivid.Envelop
	Started(vivid.Envelop)
	Finished(vivid.Envelop)
}

type QueueClass uint8

const (
	QueueUser QueueClass = iota
	QueueSystem
	QueueContinuation
)

// QueuePressureObserver 仅报告真实队列变化，快照方不读取消费者批次或业务信封。
type QueuePressureObserver interface {
	QueueChanged(QueueClass, int64)
	QueuePaused(paused, asyncWait bool)
}

func (m *UnboundedMailbox) pressureChanged(e vivid.Envelop, delta int64) {
	if observer, ok := m.observer.(QueuePressureObserver); ok {
		class := QueueUser
		if IsContinuation(e) {
			class = QueueContinuation
		} else if e.System() {
			class = QueueSystem
		}
		observer.QueueChanged(class, delta)
	}
}

func (m *UnboundedMailbox) pressurePaused() {
	if observer, ok := m.observer.(QueuePressureObserver); ok {
		observer.QueuePaused(m.IsPaused(), m.asyncSuspended.Load())
	}
}

// SetObserver 只允许在邮箱首次使用前设置，避免与投递和消费并发修改。
func (m *UnboundedMailbox) SetObserver(observer QueueObserver) { m.observer = observer }

func (m *BoundedMailbox) SetObserver(observer QueueObserver) { m.inner.SetObserver(observer) }

func (m *UnboundedMailbox) handle(envelop vivid.Envelop) {
	if m.observer == nil {
		m.handler.HandleEnvelop(envelop)
		return
	}
	m.handleObserved(envelop)
}

func (m *UnboundedMailbox) handleObserved(envelop vivid.Envelop) {
	m.pressureChanged(envelop, -1)
	m.observer.Started(envelop)
	defer m.observer.Finished(envelop)
	m.handler.HandleEnvelop(envelop)
}

// 限制包装遍历，避免自定义信封构成循环或无限代理链。
const maxEnvelopLayers = 8

func unwrapEnvelop(envelop vivid.Envelop) vivid.Envelop {
	if wrapped, ok := envelop.(interface{ UnwrapEnvelop() vivid.Envelop }); ok {
		return wrapped.UnwrapEnvelop()
	}
	return nil
}
