package remoting

import (
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
)

func (a *OutboundAdmission) pressureAdmittedLocked(e *outboundEnvelop) {
	if !a.observation.Enabled() {
		return
	}
	e.admittedAt = time.Now()
	e.pressurePrev = a.pressureTail
	if a.pressureTail != nil {
		a.pressureTail.pressureNext = e
	} else {
		a.pressureHead = e
	}
	a.pressureTail = e
	a.publishPressureLocked()
}
func (a *OutboundAdmission) pressureReleasedLocked(e *outboundEnvelop) {
	if e.admittedAt.IsZero() {
		return
	}
	if e.pressurePrev != nil {
		e.pressurePrev.pressureNext = e.pressureNext
	} else {
		a.pressureHead = e.pressureNext
	}
	if e.pressureNext != nil {
		e.pressureNext.pressurePrev = e.pressurePrev
	} else {
		a.pressureTail = e.pressurePrev
	}
	e.pressurePrev, e.pressureNext = nil, nil
	if e.encoded {
		a.encodedItems--
		a.encodedBytes -= e.encodedSize
	}
	a.publishPressureLocked()
}
func observeOutboundEncoded(envelope vivid.Envelop, size int) {
	e, ok := envelope.(*outboundEnvelop)
	if !ok || !e.admission.observation.Enabled() {
		return
	}
	a := e.admission
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, exists := a.pending[e]; !exists {
		return
	}
	if e.encoded {
		a.encodedBytes -= e.encodedSize
	} else {
		e.encoded = true
		a.encodedItems++
	}
	e.encodedSize = int64(size)
	a.encodedBytes += e.encodedSize
	a.publishPressureLocked()
}
func (a *OutboundAdmission) publishPressureLocked() {
	p := observability.PressureSnapshot{Component: observability.PressureRemotingOutbound, InstanceID: "outbound", Availability: observability.Available, PendingItems: int64(len(a.pending)), CapacityItems: int64(a.total), ItemsKnown: true, CapacityItemsKnown: true, EncodedKnown: true, EncodedItems: a.encodedItems, EncodedBytes: a.encodedBytes, OldestKnown: true, AgeOrigin: observability.AgeAdmitted}
	// 字节仅计实际编码负载；首次编码前不推算消息对象的线上大小。
	p.BytesKnown = p.PendingItems == p.EncodedItems
	if p.BytesKnown {
		p.PendingBytes = p.EncodedBytes
	}
	if a.pressureHead != nil {
		p.OldestAt = a.pressureHead.admittedAt
	}
	a.observation.UpdatePressure(p)
}
