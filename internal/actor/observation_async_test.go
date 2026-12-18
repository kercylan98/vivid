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

func operationObservedSystem(t *testing.T) (*TestSystem, *observability.Observer) {
	t.Helper()
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	system := NewTestSystem(t, vivid.WithActorSystemObserver(observer), vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))))
	t.Cleanup(func() {
		require.NoError(t, system.Stop(3*time.Second))
		require.NoError(t, observer.Close(context.Background()))
	})
	return system, observer
}

func operationHasPhase(observer *observability.Observer, path string, kind observability.Kind, phase observability.Phase) bool {
	for _, event := range observer.ReadEvents(observability.Query{ActorPath: path, Limit: 256}).Events {
		if event.Kind == kind && event.Phase == phase {
			return true
		}
	}
	return false
}

func TestObservationAsync_CapturedContextReadyAndResume(t *testing.T) {
	system, observer := operationObservedSystem(t)
	started := make(chan observability.TraceContext, 1)
	taskTrace := make(chan observability.TraceContext, 1)
	resumed := make(chan observability.TraceContext, 1)
	release := make(chan struct{})
	owner, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch ctx.Message().(type) {
		case asyncStart:
			started <- ctx.Observation()
			_, err := ctx.Async().Task(time.Second, func(taskContext context.Context) (vivid.Message, error) {
				taskTrace <- observability.TraceFromContext(taskContext)
				<-release
				return "ready", nil
			}, func(ctx vivid.ActorContext, result vivid.AsyncResult) {
				resumed <- ctx.Observation()
			})
			require.NoError(t, err)
		}
	}), vivid.WithActorMailboxCapacity(2), vivid.WithActorAsyncReentrancy(false))
	require.NoError(t, err)
	system.Tell(owner, asyncStart{})
	trace := receiveRetryResult(t, started)
	require.True(t, trace.IsValid())
	require.Equal(t, trace.TraceID, receiveRetryResult(t, taskTrace).TraceID)
	require.Eventually(t, func() bool {
		snapshot, status := observer.InspectActor(owner.GetPath())
		return status == observability.Available && snapshot.AsyncPending == 1
	}, time.Second, time.Millisecond)
	close(release)
	require.Equal(t, trace.TraceID, receiveRetryResult(t, resumed).TraceID)
	require.Eventually(t, func() bool {
		snapshot, status := observer.InspectActor(owner.GetPath())
		return status == observability.Available && snapshot.AsyncPending == 0 &&
			operationHasPhase(observer, owner.GetPath(), observability.KindAsync, observability.PhaseAsyncWait) &&
			operationHasPhase(observer, owner.GetPath(), observability.KindAsync, observability.PhaseAsyncReady) &&
			operationHasPhase(observer, owner.GetPath(), observability.KindAsync, observability.PhaseAsyncResume)
	}, time.Second, time.Millisecond)
	for _, event := range observer.ReadEvents(observability.Query{ActorPath: owner.GetPath(), Limit: 256}).Events {
		if event.Kind == observability.KindAsync {
			require.Equal(t, trace.TraceID, event.Context.TraceID)
		}
	}
}

func TestObservationAsync_CancelRetainsWorkerCapacity(t *testing.T) {
	system, observer := operationObservedSystem(t)
	handles := make(chan vivid.AsyncRequest, 1)
	workerStarted, release := make(chan struct{}), make(chan struct{})
	resumed := make(chan struct{}, 1)
	owner, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(asyncStart); !ok {
			return
		}
		handle, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) {
			close(workerStarted)
			<-release
			return nil, nil
		}, func(vivid.ActorContext, vivid.AsyncResult) { resumed <- struct{}{} })
		require.NoError(t, err)
		handles <- handle
	}))
	require.NoError(t, err)
	system.Tell(owner, asyncStart{})
	handle := receiveRetryResult(t, handles)
	receiveRetryResult(t, workerStarted)
	require.True(t, handle.Cancel())
	receiveRetryResult(t, resumed)
	snapshot, _ := observer.InspectActor(owner.GetPath())
	require.Equal(t, 1, snapshot.AsyncPending, "取消结果不代表任务协程已经退出")
	close(release)
	require.Eventually(t, func() bool {
		snapshot, _ := observer.InspectActor(owner.GetPath())
		return snapshot.AsyncPending == 0 && operationHasPhase(observer, owner.GetPath(), observability.KindAsync, observability.PhaseCancel)
	}, time.Second, time.Millisecond)
}

func TestObservationScheduler_RegistrationContextAndCancellation(t *testing.T) {
	system, observer := operationObservedSystem(t)
	traces := make(chan observability.TraceContext, 2)
	registered := make(chan observability.TraceContext, 1)
	target, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			traces <- ctx.Observation()
		}
	}))
	require.NoError(t, err)
	owner, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(asyncStart); !ok {
			return
		}
		registered <- ctx.Observation()
		_, err := ctx.Scheduler().Once(target, 20*time.Millisecond, 1)
		require.NoError(t, err)
		task, err := ctx.Scheduler().Once(target, time.Hour, 2)
		require.NoError(t, err)
		require.NoError(t, task.Cancel())
	}))
	require.NoError(t, err)
	system.Tell(owner, asyncStart{})
	trace := receiveRetryResult(t, registered)
	require.Equal(t, trace.TraceID, receiveRetryResult(t, traces).TraceID)
	require.Eventually(t, func() bool {
		return operationHasPhase(observer, owner.GetPath(), observability.KindScheduler, observability.PhaseSchedule) &&
			operationHasPhase(observer, owner.GetPath(), observability.KindScheduler, observability.PhaseTrigger) &&
			operationHasPhase(observer, owner.GetPath(), observability.KindScheduler, observability.PhaseCancel)
	}, time.Second, time.Millisecond)
	for _, event := range observer.ReadEvents(observability.Query{ActorPath: owner.GetPath(), Limit: 256}).Events {
		if event.Kind == observability.KindScheduler {
			require.Equal(t, trace.TraceID, event.Context.TraceID)
		}
	}
}
