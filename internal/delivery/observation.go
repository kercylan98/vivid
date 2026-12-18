package delivery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
)

// 生产者关联只存在内存中；恢复 outbox 时从恢复边界开始观测，不虚构停机期间。
type producerObservation struct {
	observer *observability.Observer
	trace    observability.TraceContext
	started  time.Time
	peer     string
}

func (p *Producer) observe(ctx context.Context) *producerObservation {
	if p.observer == nil {
		return nil
	}
	var trace observability.TraceContext
	if p.observer.Mode() >= observability.Diagnostics {
		trace = p.observer.NewContext(observability.TraceFromContext(ctx))
	}
	return &producerObservation{observer: p.observer, trace: trace, started: time.Now(), peer: p.address}
}

func (o *producerObservation) record(r *receipt, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, elapsed bool) {
	if o == nil {
		return
	}
	event := observability.Event{Context: o.trace, Kind: observability.KindDelivery, Phase: phase, Outcome: outcome, Reason: reason, Peer: o.peer, Layer: "producer"}
	if r != nil {
		event.MessageID = fmt.Sprintf("%s/%d", r.id, r.sequence)
	}
	if elapsed {
		event.Duration = time.Since(o.started)
	}
	o.observer.Record(event)
}

func producerObservationError(err error) (observability.Outcome, observability.Reason) {
	switch {
	case err == nil:
		return observability.OutcomeOK, observability.ReasonNone
	case errors.Is(err, vivid.ErrorDeliveryOutcomeUnknown), errors.Is(err, vivid.ErrorDeliveryStorage):
		return observability.OutcomeUnknown, observability.ReasonOther
	case errors.Is(err, vivid.ErrorDeliveryOverloaded):
		return observability.OutcomeRejected, observability.ReasonCapacity
	case errors.Is(err, vivid.ErrorDeliveryClosed):
		return observability.OutcomeRejected, observability.ReasonStopped
	case errors.Is(err, context.DeadlineExceeded):
		return observability.OutcomeTimeout, observability.ReasonTimeout
	case errors.Is(err, context.Canceled):
		return observability.OutcomeCancelled, observability.ReasonCancelled
	default:
		return observability.OutcomeError, observability.ReasonOther
	}
}
