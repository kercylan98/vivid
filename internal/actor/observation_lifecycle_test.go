package actor

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestObservationSamePathReplacementHasNewInstance(t *testing.T) {
	system, observer := operationObservedSystem(t)
	makeActor := func() vivid.ActorRef {
		ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
			if _, ok := ctx.Message().(int); ok {
				ctx.Reply(1)
			}
		}), vivid.WithActorName("replace-observed"))
		require.NoError(t, err)
		_, err = system.Ask(ref, 1, time.Second).Result()
		require.NoError(t, err)
		return ref
	}
	first := makeActor()
	before, status := observer.InspectActor(first.GetPath())
	require.Equal(t, observability.Available, status)
	system.Kill(first, false)
	require.Eventually(t, func() bool {
		_, exists := system.actorContexts.Load(first.GetPath())
		return !exists
	}, time.Second, time.Millisecond)
	second := makeActor()
	after, status := observer.InspectActor(second.GetPath())
	require.Equal(t, observability.Available, status)
	require.NotEqual(t, before.InstanceID, after.InstanceID)
	old, status := observer.InspectActor(before.InstanceID)
	require.Equal(t, observability.Available, status)
	require.Equal(t, "stopped", old.Lifecycle)
}

func TestObservationHandlerPanicHasSafeReason(t *testing.T) {
	system, observer := operationObservedSystem(t)
	ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			panic("private-business-fault")
		}
	}))
	require.NoError(t, err)
	system.Tell(ref, 1)
	require.Eventually(t, func() bool {
		for _, e := range observer.ReadEvents(observability.Query{ActorPath: ref.GetPath()}).Events {
			if e.Layer == "handler" && e.Phase == observability.PhaseReturn && e.Outcome == observability.OutcomeError && e.Reason == observability.ReasonPanic {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond)
}

func TestObservationSchedulerTriggerMeasuresDueLateness(t *testing.T) {
	system, observer := operationObservedSystem(t)
	target, err := system.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}))
	require.NoError(t, err)
	owner, err := system.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}))
	require.NoError(t, err)
	value, _ := system.actorContexts.Load(owner.GetPath())
	ctx := value.(*Context)
	scheduler := ctx.scheduler.Load()
	operation := ctx.captureOperationObservation()
	operation.trace = observer.NewContext(observability.TraceContext{})
	task := &scheduledTask{reference: "delayed", observation: operation}
	scheduler.deliver(task, target, 1, time.Now().Add(-25*time.Millisecond))
	var trigger, send *observability.Event
	for _, e := range observer.ReadEvents(observability.Query{ActorPath: owner.GetPath()}).Events {
		if e.Kind != observability.KindScheduler {
			continue
		}
		if e.Phase == observability.PhaseTrigger {
			copy := e
			trigger = &copy
		}
		if e.Phase == observability.PhaseSend {
			copy := e
			send = &copy
		}
	}
	require.NotNil(t, trigger)
	require.NotNil(t, send)
	require.GreaterOrEqual(t, trigger.Duration, 25*time.Millisecond)
	require.Equal(t, trigger.Context.TraceID, send.Context.TraceID)
}
