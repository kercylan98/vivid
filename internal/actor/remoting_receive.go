package actor

import (
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/internal/virtual"
)

// 虚拟物理引用沿用底层框架邮箱额度，不按身份路径创建另一份接收预算。
func (m *virtualMailbox) ReserveReceive(e vivid.Envelop, size int, budget *mailbox.ReceiveBudget) (vivid.Envelop, error) {
	if receiving, ok := m.Mailbox.(interface {
		ReserveReceive(vivid.Envelop, int, *mailbox.ReceiveBudget) (vivid.Envelop, error)
	}); ok {
		return receiving.ReserveReceive(e, size, budget)
	}
	return nil, vivid.ErrorMailboxAdmissionUnsupported
}

func (m *virtualMailbox) CloseReceive() {
	if receiving, ok := m.Mailbox.(interface{ CloseReceive() }); ok {
		receiving.CloseReceive()
	}
}

// 逻辑调用在进入归属复核队列前占用最终目标的额度，直到实际业务回调返回。
func (m *virtualIngressMailbox) ReserveReceive(e vivid.Envelop, size int, budget *mailbox.ReceiveBudget) (vivid.Envelop, error) {
	request, ok := e.Message().(*virtual.RoutedDelivery)
	if !ok || request == nil {
		return e, nil
	}
	target := m.target(request)
	v := target.coordinator
	v.mu.Lock()
	defer v.mu.Unlock()
	entry := v.entries[virtualKey{kind: request.Kind, name: request.Name}]
	if entry == nil || entry.mailbox == nil {
		return e, nil
	}
	return entry.mailbox.ReserveReceive(e, size, budget)
}
