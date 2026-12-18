package clusterstore

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestRuntimeObservation_OutcomesAndNoPayload(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	a := &RaftActor{opts: RaftActorOptions{Observation: observer}}
	for _, sample := range []struct {
		err      error
		conflict bool
		outcome  observability.Outcome
		reason   observability.Reason
	}{
		{nil, false, observability.OutcomeOK, observability.ReasonNone},
		{nil, true, observability.OutcomeRejected, observability.ReasonOwnership},
		{ErrRaftOutcomeUnknown, false, observability.OutcomeUnknown, observability.ReasonUnavailable},
		{context.DeadlineExceeded, false, observability.OutcomeTimeout, observability.ReasonTimeout},
		{ErrRaftOperationCapacity, false, observability.OutcomeRejected, observability.ReasonCapacity},
	} {
		a.recordRuntimeRequest(true, sample.err, sample.conflict, time.Now().Add(-time.Millisecond))
		events := observer.ReadEvents(observability.Query{}).Events
		event := events[len(events)-1]
		require.Equal(t, sample.outcome, event.Outcome)
		require.Equal(t, sample.reason, event.Reason)
		require.Equal(t, "raft.execute", event.Layer)
		require.Positive(t, event.Duration)
		require.Empty(t, event.ActorPath)
		require.Empty(t, event.MessageType)
		require.Empty(t, event.RequestID)
	}
}
