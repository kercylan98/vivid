package actor

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/internal/messages"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestObservationBlockedActorTimeoutAndLateReply(t *testing.T) {
	system, observer := operationObservedSystem(t)
	entered, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			close(entered)
			<-release
			ctx.Reply("late")
			close(returned)
		}
	}), vivid.WithActorName("blocked"))
	require.NoError(t, err)
	f := system.Ask(ref, 1, 50*time.Millisecond)
	<-entered
	snapshot, state := observer.InspectActor(ref.GetPath())
	require.Equal(t, observability.Available, state)
	require.Equal(t, "handling", snapshot.Stage)
	require.NotZero(t, snapshot.ProcessingSince)
	require.True(t, snapshot.CurrentTrace.IsValid())
	require.NotEmpty(t, snapshot.CurrentRequestID)
	_, err = f.Result()
	require.ErrorIs(t, err, vivid.ErrorFutureTimeout)
	requests := observer.FindRequests(observability.Query{RequestID: snapshot.CurrentRequestID})
	require.Len(t, requests.Requests, 1)
	require.Eventually(t, func() bool {
		page := observer.FindRequests(observability.Query{RequestID: snapshot.CurrentRequestID})
		return len(page.Requests) == 1 && page.Requests[0].Terminal
	}, time.Second, time.Millisecond)
	requests = observer.FindRequests(observability.Query{RequestID: snapshot.CurrentRequestID})
	require.Equal(t, observability.OutcomeTimeout, requests.Requests[0].Outcome)
	close(release)
	<-returned
	require.Eventually(t, func() bool {
		for _, event := range observer.ReadEvents(observability.Query{RequestID: snapshot.CurrentRequestID}).Events {
			if event.ActorPath == ref.GetPath() && event.Phase == observability.PhaseReturn {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond)
	requests = observer.FindRequests(observability.Query{RequestID: snapshot.CurrentRequestID})
	require.Equal(t, observability.OutcomeTimeout, requests.Requests[0].Outcome)
	require.True(t, requests.Requests[0].Terminal)
}

func TestObservationPausedBoundedMailboxAndRejection(t *testing.T) {
	system, observer := operationObservedSystem(t)
	paused := make(chan struct{})
	ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(*vivid.OnLaunch); ok {
			ctx.(*Context).onCommand(&messages.NoneArgsCommandMessage{Command: messages.CommandPauseMailbox})
			close(paused)
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	<-paused
	first := system.Ask(ref, 1, time.Second)
	_, err = system.Ask(ref, 2, time.Second).Result()
	require.ErrorIs(t, err, vivid.ErrorMailboxOverloaded)
	snapshot, state := observer.InspectActor(ref.GetPath())
	require.Equal(t, observability.Available, state)
	require.True(t, snapshot.Paused)
	require.True(t, snapshot.DepthKnown)
	require.EqualValues(t, 1, snapshot.Pending)
	require.EqualValues(t, 1, snapshot.QueueCapacity)
	require.True(t, operationHasPhase(observer, ref.GetPath(), observability.KindMessage, observability.PhaseReject))
	first.Close(context.Canceled)
}

type observationSecret struct{ Secret string }

func (*observationSecret) String() string { panic("must not inspect payload") }

func TestObservationExplicitOutcomeAndNoPayloadRetention(t *testing.T) {
	system, observer := operationObservedSystem(t)
	done := make(chan struct{})
	ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(*observationSecret); ok {
			ctx.MarkObservation(observability.OutcomeUnhandled, observability.ReasonUnsupported)
			close(done)
		}
	}))
	require.NoError(t, err)
	system.Tell(ref, &observationSecret{Secret: "never-observe-6cd45"})
	<-done
	require.Eventually(t, func() bool {
		for _, event := range observer.ReadEvents(observability.Query{ActorPath: ref.GetPath()}).Events {
			if event.Phase == observability.PhaseReturn && event.Outcome == observability.OutcomeUnhandled {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond)
	var output strings.Builder
	require.NoError(t, observer.WriteJSON(&output))
	require.NotContains(t, output.String(), "never-observe-6cd45")
	require.True(t, json.Valid([]byte(output.String())))
}

func TestObservationRemotingCorrelatesActualStages(t *testing.T) {
	observers := make([]*observability.Observer, 2)
	systems := make([]*System, 2)
	for i := range systems {
		var err error
		observers[i], err = observability.New(observability.Options{Mode: observability.Diagnostics})
		require.NoError(t, err)
		systems[i] = NewSystem(vivid.WithActorSystemObserver(observers[i]), vivid.WithActorSystemRemoting(admissionSystemAddress(t)),
			vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) {
				registry.RegisterMessage("observation-message", new(topicTestMessage))
			})),
			vivid.WithActorSystemLogger(log.NewSilentLogger()))
		require.NoError(t, systems[i].Start())
		sys, obs := systems[i], observers[i]
		t.Cleanup(func() {
			require.NoError(t, sys.Stop(3*time.Second))
			require.NoError(t, obs.Close(context.Background()))
		})
	}
	received := make(chan observability.TraceContext, 1)
	ref, err := systems[1].ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(*topicTestMessage); ok {
			received <- ctx.Observation()
			ctx.Reply(value)
		}
	}))
	require.NoError(t, err)
	value, err := systems[0].Ask(ref.Clone(), &topicTestMessage{Value: 42}, time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, &topicTestMessage{Value: 42}, value)
	trace := <-received
	require.True(t, trace.IsValid())
	for i, obs := range observers {
		require.Eventually(t, func() bool {
			phases := map[observability.Phase]bool{}
			for _, e := range obs.ReadEvents(observability.Query{TraceID: trace.TraceID, Limit: 256}).Events {
				phases[e.Phase] = true
			}
			if i == 0 {
				return phases[observability.PhaseSend] && phases[observability.PhaseEncode] && phases[observability.PhaseWrite] && phases[observability.PhaseComplete]
			}
			return phases[observability.PhaseReceive] && phases[observability.PhaseEnqueue] && phases[observability.PhaseReturn] && phases[observability.PhaseReply]
		}, time.Second, time.Millisecond)
	}
}

func TestObservationCustomMailboxDepthUnknown(t *testing.T) {
	system, observer := operationObservedSystem(t)
	done := make(chan struct{})
	custom := &observationCustomMailbox{}
	ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			close(done)
		}
	}), func(options *vivid.ActorOptions) { options.Mailbox = custom })
	require.NoError(t, err)
	value, _ := system.actorContexts.Load(ref.GetPath())
	custom.handler = value.(*Context)
	system.Tell(ref, 1)
	<-done
	snapshot, state := observer.InspectActor(ref.GetPath())
	require.Equal(t, observability.Available, state)
	require.False(t, snapshot.DepthKnown)
}

// 自定义邮箱只转交测试消息；没有声称队列占用能力。
type observationCustomMailbox struct {
	handler vivid.EnvelopHandler
	mu      sync.Mutex
}

func (*observationCustomMailbox) Pause()           {}
func (*observationCustomMailbox) Resume()          {}
func (m *observationCustomMailbox) IsPaused() bool { m.mu.Lock(); defer m.mu.Unlock(); return false }
func (m *observationCustomMailbox) Enqueue(e vivid.Envelop) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, launch := e.Message().(*vivid.OnLaunch); launch {
		return
	}
	if m.handler != nil {
		m.handler.HandleEnvelop(e)
	}
}

func TestObservationWrappedReceivedAndBoundedAdmissionRelease(t *testing.T) {
	system, observer := operationObservedSystem(t)
	done := make(chan struct{}, 2)
	ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			done <- struct{}{}
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	ctxValue, _ := system.actorContexts.Load(ref.GetPath())
	ctx := ctxValue.(*Context)
	m := ctx.mailbox.(*mailbox.BoundedMailbox)
	budget := mailbox.NewReceiveBudget(1, 100, 1, 100)
	for i := 0; i < 2; i++ {
		e, err := m.ReserveReceive(mailbox.NewEnvelop(false, system.Ref(), ref, i), 10, budget)
		require.NoError(t, err)
		require.NoError(t, m.TryEnqueue(e))
		<-done
		require.Eventually(t, func() bool { snap, _ := observer.InspectActor(ref.GetPath()); return snap.Stage == "idle" }, time.Second, time.Millisecond)
	}
}
