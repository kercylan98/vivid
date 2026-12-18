package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestObservationMetricsAvoidsIdentityAndRetainedState(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Metrics})
	require.NoError(t, err)
	system := NewTestSystem(t, vivid.WithActorSystemObserver(observer), vivid.WithActorSystemLogger(log.NewSilentLogger()))
	t.Cleanup(func() {
		require.NoError(t, system.Stop(time.Second))
		require.NoError(t, observer.Close(context.Background()))
	})
	identities := make(chan observability.TraceContext, 1)
	ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			identities <- ctx.Observation()
			ctx.Reply(1)
		}
	}))
	require.NoError(t, err)
	_, err = system.Ask(ref, 1, time.Second).Result()
	require.NoError(t, err)
	require.False(t, (<-identities).IsValid())
	require.Eventually(t, func() bool {
		for _, metric := range observer.SnapshotSystem().Metrics {
			if metric.Kind == observability.KindRequest && metric.Phase == observability.PhaseComplete {
				return metric.Count == 1
			}
		}
		return false
	}, time.Second, time.Millisecond)
	snapshot := observer.SnapshotSystem()
	require.Empty(t, snapshot.Actors)
	require.Empty(t, snapshot.Requests)
	require.Empty(t, observer.ReadEvents(observability.Query{}).Events)
	require.Zero(t, snapshot.Coverage.BufferItems)
	_, availability := observer.InspectActor(ref.GetPath())
	require.Equal(t, observability.Disabled, availability)
	value, _ := system.actorContexts.Load(ref.GetPath())
	actor := value.(*Context)
	require.Empty(t, actor.observation.snapshot.InstanceID)
	require.NotNil(t, actor.observation.metrics)
}

func TestObservationMetricsSendIsPendingAndSpawnHasAdmission(t *testing.T) {
	for _, mode := range []observability.Mode{observability.Metrics, observability.Diagnostics} {
		t.Run(map[observability.Mode]string{observability.Metrics: "metrics", observability.Diagnostics: "diagnostics"}[mode], func(t *testing.T) {
			observer, err := observability.New(observability.Options{Mode: mode})
			require.NoError(t, err)
			system := NewTestSystem(t, vivid.WithActorSystemObserver(observer), vivid.WithActorSystemLogger(log.NewSilentLogger()))
			t.Cleanup(func() {
				require.NoError(t, system.Stop(time.Second))
				require.NoError(t, observer.Close(context.Background()))
			})
			count := func(kind observability.Kind, phase observability.Phase, outcome observability.Outcome) uint64 {
				var total uint64
				for _, row := range observer.SnapshotSystem().Metrics {
					if row.Kind == kind && row.Phase == phase && row.Outcome == outcome {
						total += row.Count
					}
				}
				return total
			}
			beforeSpawn := count(observability.KindActor, observability.PhaseSpawn, observability.OutcomePending)
			done := make(chan struct{}, 1)
			ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if value, ok := ctx.Message().(int); ok {
					if value == 1 {
						ctx.Tell(ctx.Ref(), 2)
					} else {
						done <- struct{}{}
					}
				}
			}))
			require.NoError(t, err)
			require.Equal(t, beforeSpawn+1, count(observability.KindActor, observability.PhaseSpawn, observability.OutcomePending))
			beforeSend := count(observability.KindMessage, observability.PhaseSend, observability.OutcomePending)
			system.Tell(ref, 1)
			receiveRetryResult(t, done)
			require.Eventually(t, func() bool {
				return count(observability.KindMessage, observability.PhaseSend, observability.OutcomePending) >= beforeSend+2
			}, time.Second, time.Millisecond)
			require.Zero(t, count(observability.KindMessage, observability.PhaseSend, observability.OutcomeOK))
		})
	}
}
