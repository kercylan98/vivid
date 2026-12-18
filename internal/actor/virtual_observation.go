package actor

import (
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/kercylan98/vivid/pkg/observability"
)

func virtualObservationContext(ctx context.Context, meta virtualObservation) context.Context {
	ctx = context.WithValue(ctx, virtualObservationKey{}, meta)
	return observability.ContextWithTrace(ctx, meta.trace)
}

func virtualObservationStart(observer *observability.Observer) time.Time {
	if observer.Enabled() {
		return time.Now()
	}
	return time.Time{}
}

func recordVirtualObservation(observer *observability.Observer, ctx context.Context, started time.Time, phase observability.Phase, layer string, status virtual.DeliveryStatus, err error) {
	if started.IsZero() || !observer.Enabled() {
		return
	}
	outcome, reason := observationError(err)
	switch {
	case errors.Is(err, errVirtualDeliveryUnknown), errors.Is(err, errVirtualActivationUnknown), errors.Is(err, clusterstore.ErrRaftOutcomeUnknown):
		outcome, reason = observability.OutcomeUnknown, observability.ReasonUnavailable
	case errors.Is(err, clusterstore.ErrVirtualOwnershipConflict), status == virtual.DeliveryStale:
		outcome, reason = observability.OutcomeRejected, observability.ReasonOwnership
	case errors.Is(err, errVirtualRouterBusy), errors.Is(err, vivid.ErrorVirtualPendingMessagesFull), errors.Is(err, vivid.ErrorVirtualActivationLimitReached), status == virtual.DeliveryOverloaded:
		outcome, reason = observability.OutcomeRejected, observability.ReasonCapacity
	case status == virtual.DeliveryStopped:
		outcome, reason = observability.OutcomeRejected, observability.ReasonStopped
	case status == virtual.DeliveryUnavailable:
		outcome, reason = observability.OutcomeRejected, observability.ReasonUnavailable
	case status == virtual.DeliveryInvalid:
		outcome, reason = observability.OutcomeRejected, observability.ReasonCodec
	}
	meta, _ := ctx.Value(virtualObservationKey{}).(virtualObservation)
	trace := observability.TraceFromContext(ctx)
	if meta.trace.IsValid() {
		trace = meta.trace
	}
	observer.Record(observability.Event{Context: trace, RequestID: meta.requestID, MessageID: meta.messageID, Kind: observability.KindVirtual, Phase: phase, Layer: layer, Outcome: outcome, Reason: reason, Duration: time.Since(started)})
}
