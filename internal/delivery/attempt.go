package delivery

import (
	"fmt"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

type producerAttempt struct {
	observation *producerObservation
	receipt     *receipt
	id          string
	number      uint64
	started     time.Time
	op          uint8
}

func (p *Producer) beginAttempt(o *producerObservation, r *receipt, op uint8) *producerAttempt {
	if p.observer == nil {
		return nil
	}
	if o == nil {
		o = p.observe(p.ctx)
	}
	n := p.attempts.Add(1)
	logicalAttempt := n
	if r != nil {
		logicalAttempt = r.attempts.Add(1)
	}
	id := ""
	if p.observer.Mode() >= observability.Diagnostics {
		id = fmt.Sprintf("%s/%d", p.id, n)
	}
	a := &producerAttempt{o, r, id, logicalAttempt, time.Now(), op}
	a.record(observability.OutcomePending, observability.ReasonNone, 0)
	return a
}
func (a *producerAttempt) record(outcome observability.Outcome, reason observability.Reason, duration time.Duration) {
	if a == nil {
		return
	}
	o := a.observation
	e := observability.Event{Context: o.trace, AttemptID: a.id, Kind: observability.KindDelivery, Phase: observability.PhaseSend, Layer: "delivery.attempt", Peer: o.peer, Outcome: outcome, Reason: reason, Duration: duration, Value: int64(a.number)}
	if a.receipt != nil {
		e.MessageID = fmt.Sprintf("%s/%d", a.receipt.id, a.receipt.sequence)
	}
	o.observer.Record(e)
}
func (a *producerAttempt) finish(err error) {
	if a == nil {
		return
	}
	outcome, reason := producerObservationError(err)
	a.record(outcome, reason, time.Since(a.started))
}
