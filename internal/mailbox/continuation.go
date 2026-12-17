package mailbox

import "github.com/kercylan98/vivid"

// continuationEnvelop 只由框架创建；独立队列可越过异步等待，但不能越过显式暂停。
type continuationEnvelop struct{ vivid.Envelop }

func NewContinuation(sender, receiver vivid.ActorRef, message vivid.Message) vivid.Envelop {
	return &continuationEnvelop{NewEnvelop(true, sender, receiver, message)}
}
func IsContinuation(e vivid.Envelop) bool { _, ok := e.(*continuationEnvelop); return ok }

func (m *UnboundedMailbox) SetAsyncSuspended(suspended bool) {
	m.lock.Lock()
	m.asyncSuspended.Store(suspended)
	start := !suspended && m.status == idle
	if start {
		m.status = processing
	}
	m.lock.Unlock()
	if start {
		go m.process()
	}
}
func (m *BoundedMailbox) SetAsyncSuspended(suspended bool) { m.inner.SetAsyncSuspended(suspended) }
