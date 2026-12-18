package clusterstore

import (
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

func (a *RaftActor) recordRuntimeRequest(write bool, err error, conflict bool, started ...time.Time) {
	if !a.opts.Observation.Enabled() {
		return
	}
	outcome, reason := observability.OutcomeOK, observability.ReasonNone
	switch {
	case errors.Is(err, ErrRaftOutcomeUnknown):
		outcome, reason = observability.OutcomeUnknown, observability.ReasonUnavailable
	case errors.Is(err, ErrRaftExecutionTimeout), errors.Is(err, ErrRaftReadTimeout), errors.Is(err, context.DeadlineExceeded):
		outcome, reason = observability.OutcomeTimeout, observability.ReasonTimeout
	case errors.Is(err, ErrRaftNotLeader):
		outcome, reason = observability.OutcomeRejected, observability.ReasonOwnership
	case errors.Is(err, ErrRaftOperationCapacity), errors.Is(err, ErrRaftExecutionCapacity), errors.Is(err, ErrRaftReadCapacity), errors.Is(err, ErrRaftCapacity), errors.Is(err, ErrCapacity), errors.Is(err, ErrJournalCapacity):
		outcome, reason = observability.OutcomeRejected, observability.ReasonCapacity
	case err != nil:
		outcome, reason = observability.OutcomeError, observability.ReasonUnavailable
	case conflict:
		outcome, reason = observability.OutcomeRejected, observability.ReasonOwnership
	}
	duration := time.Duration(0)
	if len(started) > 0 && !started[0].IsZero() {
		duration = time.Since(started[0])
	}
	layer := "raft.read"
	if write {
		layer = "raft.execute"
	}
	group, _ := RaftControlGroup(a.opts.Config)
	a.opts.Observation.Record(observability.Event{Group: group, Kind: observability.KindStore, Phase: observability.PhaseConsensus, Outcome: outcome, Reason: reason, Layer: layer, Duration: duration})
}
