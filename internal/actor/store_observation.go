package actor

import (
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/observability"
)

// 只捕获值身份和观测器，不让保存状态的回调持有 Actor 或业务负载。
func beginStoreObservation(observer *observability.Observer, ctx context.Context) (context.Context, observability.TraceContext, time.Time) {
	if !observer.Enabled() {
		return ctx, observability.TraceContext{}, time.Time{}
	}
	trace := observer.NewContext(observability.TraceFromContext(ctx))
	if ctx == nil {
		return nil, trace, time.Now()
	}
	return observability.ContextWithTrace(ctx, trace), trace, time.Now()
}

func recordStoreObservation(observer *observability.Observer, trace observability.TraceContext, started time.Time, kind observability.Kind, phase observability.Phase, layer string, err error) {
	if !observer.Enabled() {
		return
	}
	outcome, reason := observationError(err)
	switch {
	case errors.Is(err, vivid.ErrorClusterStoreOutcomeUnknown), errors.Is(err, vivid.ErrorVirtualOutcomeUnknown), errors.Is(err, clusterstore.ErrRaftOutcomeUnknown):
		outcome, reason = observability.OutcomeUnknown, observability.ReasonUnavailable
	case errors.Is(err, vivid.ErrorClusterStoreConflict), errors.Is(err, vivid.ErrorVirtualStateConflict):
		outcome, reason = observability.OutcomeRejected, observability.ReasonOwnership
	case errors.Is(err, vivid.ErrorClusterStoreCapacity), errors.Is(err, vivid.ErrorClusterStoreOverloaded), errors.Is(err, vivid.ErrorVirtualStateCapacity):
		outcome, reason = observability.OutcomeRejected, observability.ReasonCapacity
	case errors.Is(err, vivid.ErrorIllegalArgument):
		outcome, reason = observability.OutcomeRejected, observability.ReasonCodec
	}
	observer.Record(observability.Event{Context: trace, Kind: kind, Phase: phase, Layer: layer, Outcome: outcome, Reason: reason, Duration: time.Since(started)})
}
