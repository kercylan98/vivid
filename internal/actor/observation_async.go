package actor

import (
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
)

// operationObservation 只在启用观测时申请，后台操作不读取 Actor 的当前信封。
type operationObservation struct {
	trace                observability.TraceContext
	requestID, messageID string
	started              time.Time
	readyAt              time.Time // 异步结果选定后不再修改，由 asyncEntry.owner.mu 发布
}

type operationEnvelop struct {
	vivid.Envelop
	observation *operationObservation
}

func (e *operationEnvelop) UnwrapEnvelop() vivid.Envelop { return e.Envelop }
func (e *operationEnvelop) ObservationContext() observability.TraceContext {
	return e.observation.trace
}
func (e *operationEnvelop) ObservationRequestID() string { return e.observation.requestID }
func (e *operationEnvelop) ObservationMessageID() string { return e.observation.messageID }

func (c *Context) captureOperationObservation() *operationObservation {
	if c.observation == nil {
		return nil
	}
	trace, requestID, messageID := c.observationMetadata()
	return &operationObservation{trace: trace, requestID: requestID, messageID: messageID, started: time.Now()}
}

func (c *Context) observeOperation(o *operationObservation, kind observability.Kind, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, duration time.Duration) {
	if o != nil {
		c.observeCaptured(o.trace, o.requestID, o.messageID, kind, phase, outcome, reason, duration)
	}
}

func asyncObservationOutcome(err error) (observability.Outcome, observability.Reason) {
	switch {
	case err == nil:
		return observability.OutcomeOK, observability.ReasonNone
	case errors.Is(err, context.Canceled):
		return observability.OutcomeCancelled, observability.ReasonCancelled
	case errors.Is(err, vivid.ErrorFutureTimeout), errors.Is(err, context.DeadlineExceeded):
		return observability.OutcomeTimeout, observability.ReasonTimeout
	case errors.Is(err, vivid.ErrorAsyncClosed), errors.Is(err, vivid.ErrorActorDeaded):
		return observability.OutcomeCancelled, observability.ReasonStopped
	default:
		return observability.OutcomeError, observability.ReasonOther
	}
}

func (e *asyncEntry) observeResult(phase observability.Phase, err error) {
	if e.observation == nil {
		return
	}
	outcome, reason := asyncObservationOutcome(err)
	if outcome == observability.OutcomeCancelled {
		phase = observability.PhaseCancel
	}
	e.owner.owner.observeOperation(e.observation, observability.KindAsync, phase, outcome, reason, time.Since(e.observation.started))
}
