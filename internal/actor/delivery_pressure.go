package actor

import (
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

func (c *deliveryConsumer) pressureAdmittedLocked(e *deliveryEvent) {
	if !c.broker.system.observer.Enabled() {
		return
	}
	e.admittedAt = time.Now()
	e.pressurePrev = c.pressureTail
	if c.pressureTail != nil {
		c.pressureTail.pressureNext = e
	} else {
		c.pressureHead = e
	}
	c.pressureTail = e
	c.publishPressureLocked()
}
func (c *deliveryConsumer) pressureReleasedLocked(e *deliveryEvent) {
	if e.admittedAt.IsZero() {
		return
	}
	if e.pressurePrev != nil {
		e.pressurePrev.pressureNext = e.pressureNext
	} else {
		c.pressureHead = e.pressureNext
	}
	if e.pressureNext != nil {
		e.pressureNext.pressurePrev = e.pressurePrev
	} else {
		c.pressureTail = e.pressurePrev
	}
	e.pressurePrev, e.pressureNext = nil, nil
	c.publishPressureLocked()
}
func (c *deliveryConsumer) publishPressureLocked() {
	o := c.broker.system.observer
	if !o.Enabled() {
		return
	}
	p := observability.PressureSnapshot{Component: observability.PressureDeliveryConsumer, InstanceID: c.name, Availability: observability.Available, PendingItems: int64(c.pending), PendingBytes: int64(c.bytes), CapacityItems: int64(c.options.Capacity), CapacityBytes: int64(c.options.MaxBytes), ItemsKnown: true, BytesKnown: true, CapacityItemsKnown: true, CapacityBytesKnown: true, OldestKnown: true, AgeOrigin: observability.AgeAdmitted}
	if c.pressureHead != nil {
		p.OldestAt = c.pressureHead.admittedAt
	}
	o.UpdatePressure(p)
}
