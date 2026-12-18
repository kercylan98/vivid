package actor

import (
	"strconv"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

var topicPressureIDs atomic.Uint64

func (s *topicSubscription) ensurePressureIDLocked() {
	if s.pressureID == "" {
		s.pressureID = "subscription/" + strconv.FormatUint(topicPressureIDs.Add(1), 10)
	}
}

func (s *topicSubscription) pressureAdmittedLocked(e *topicEvent) {
	if !s.broker.system.observer.Enabled() {
		return
	}
	s.ensurePressureIDLocked()
	e.admittedAt = time.Now()
	e.pressurePrev = s.pressureTail
	if s.pressureTail != nil {
		s.pressureTail.pressureNext = e
	} else {
		s.pressureHead = e
	}
	s.pressureTail = e
	s.publishPressureLocked()
}
func (s *topicSubscription) pressureReleasedLocked(e *topicEvent) {
	if e.admittedAt.IsZero() {
		return
	}
	if e.pressurePrev != nil {
		e.pressurePrev.pressureNext = e.pressureNext
	} else {
		s.pressureHead = e.pressureNext
	}
	if e.pressureNext != nil {
		e.pressureNext.pressurePrev = e.pressurePrev
	} else {
		s.pressureTail = e.pressurePrev
	}
	e.pressurePrev, e.pressureNext = nil, nil
	s.publishPressureLocked()
}
func (s *topicSubscription) publishPressureLocked() {
	o := s.broker.system.observer
	if !o.Enabled() {
		return
	}
	p := observability.PressureSnapshot{Component: observability.PressureTopicSubscription, InstanceID: s.pressureID, Availability: observability.Available, PendingItems: int64(len(s.pending)), PendingBytes: int64(s.bytes), CapacityItems: int64(s.options.Capacity), CapacityBytes: int64(s.options.MaxBytes), ItemsKnown: true, BytesKnown: true, CapacityItemsKnown: true, CapacityBytesKnown: true, OldestKnown: true, AgeOrigin: observability.AgeAdmitted}
	if s.pressureHead != nil {
		p.OldestAt = s.pressureHead.admittedAt
	}
	o.UpdatePressure(p)
}
