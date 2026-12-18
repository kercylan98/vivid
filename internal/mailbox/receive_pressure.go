package mailbox

import (
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

func (b *ReceiveBudget) pressureAdmittedLocked(e *receivedEnvelop) {
	if !b.observation.Enabled() {
		return
	}
	e.admittedAt = time.Now()
	e.pressurePrev = b.pressureTail
	if b.pressureTail != nil {
		b.pressureTail.pressureNext = e
	} else {
		b.pressureHead = e
	}
	b.pressureTail = e
	b.publishPressureLocked()
}
func (b *ReceiveBudget) pressureReleasedLocked(e *receivedEnvelop) {
	if e.admittedAt.IsZero() {
		return
	}
	if e.pressurePrev != nil {
		e.pressurePrev.pressureNext = e.pressureNext
	} else {
		b.pressureHead = e.pressureNext
	}
	if e.pressureNext != nil {
		e.pressureNext.pressurePrev = e.pressurePrev
	} else {
		b.pressureTail = e.pressurePrev
	}
	e.pressurePrev, e.pressureNext = nil, nil
	b.publishPressureLocked()
}
func (b *ReceiveBudget) publishPressureLocked() {
	p := observability.PressureSnapshot{Component: observability.PressureRemotingReceive, InstanceID: "receive", Availability: observability.Available, PendingItems: int64(b.count), PendingBytes: int64(b.bytes), CapacityItems: int64(b.capacity), CapacityBytes: int64(b.maxBytes), ItemsKnown: true, BytesKnown: true, CapacityItemsKnown: true, CapacityBytesKnown: true, OldestKnown: true, AgeOrigin: observability.AgeAdmitted}
	if b.pressureHead != nil {
		p.OldestAt = b.pressureHead.admittedAt
	}
	b.observation.UpdatePressure(p)
}
