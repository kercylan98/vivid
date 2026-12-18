package delivery

import "github.com/kercylan98/vivid/pkg/observability"

func (p *Producer) publishPressureLocked() {
	if p.observer == nil {
		return
	}
	s := observability.PressureSnapshot{Component: observability.PressureDeliveryProducer, InstanceID: p.id, Peer: p.address, Availability: observability.Available, PendingItems: int64(len(p.queue)), PendingBytes: int64(p.bytes), CapacityItems: int64(p.options.Capacity), CapacityBytes: int64(p.options.MaxBytes), ItemsKnown: true, BytesKnown: true, CapacityItemsKnown: true, CapacityBytesKnown: true, OldestKnown: true, AgeOrigin: observability.AgeAdmitted}
	if len(p.queue) > 0 {
		s.OldestAt = p.queue[0].admittedAt
		if p.queue[0].restored {
			s.AgeOrigin = observability.AgeRestored
		}
	}
	p.observer.UpdatePressure(s)
}
