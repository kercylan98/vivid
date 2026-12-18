package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestStoreObservation_PreservesContextAndUnknownResult(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	parent := observer.NewContext(observability.TraceContext{})
	ctx, cancel := context.WithTimeout(observability.ContextWithTrace(context.Background(), parent), time.Minute)
	defer cancel()
	derived, trace, started := beginStoreObservation(observer, ctx)
	wantDeadline, _ := ctx.Deadline()
	deadline, _ := derived.Deadline()
	require.Equal(t, wantDeadline, deadline)
	require.Equal(t, parent.TraceID, trace.TraceID)
	require.Equal(t, parent.SpanID, trace.ParentSpanID)
	recordStoreObservation(observer, trace, started, observability.KindStore, observability.PhaseComplete, "store.write", vivid.ErrorClusterStoreOutcomeUnknown)
	events := observer.ReadEvents(observability.Query{}).Events
	require.Len(t, events, 1)
	require.Equal(t, observability.OutcomeUnknown, events[0].Outcome)
	cancel()
	require.ErrorIs(t, derived.Err(), context.Canceled)
	invalid, _, _ := beginStoreObservation(observer, nil)
	require.Nil(t, invalid, "观测不能将非法 nil Context 改为有效调用")
	unchanged, _, offStarted := beginStoreObservation(nil, ctx)
	require.Same(t, ctx, unchanged)
	require.True(t, offStarted.IsZero())
}
