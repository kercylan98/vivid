package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestObservationPressure_QueuesSchedulerAndErrors(t *testing.T) {
	s, o := operationObservedSystem(t)
	ref, err := s.ActorOf(vivid.ActorFN(func(c vivid.ActorContext) {
		if _, ok := c.Message().(int); ok {
			c.MarkObservation(observability.OutcomeError, observability.ReasonOther)
			c.Reply(true)
		}
	}), vivid.WithActorMailboxCapacity(2))
	require.NoError(t, err)
	c := func() *Context { v, _ := s.actorContexts.Load(ref.GetPath()); return v.(*Context) }()
	require.NoError(t, s.Ask(ref, 1, time.Second).Wait())
	// 回复可在 handler 返回前被调用方收到，先等待真正发布的完成与错误事实。
	require.Eventually(t, func() bool {
		snapshot, _ := o.InspectActor(ref.GetPath())
		return snapshot.Stage == "idle" && snapshot.ErrorCount > 0
	}, time.Second, time.Millisecond)
	c.mailbox.Pause()
	c.mailbox.Enqueue(mailbox.NewEnvelop(false, s.Ref(), ref, 1))
	c.mailbox.Enqueue(mailbox.NewContinuation(s.Ref(), ref, 1))
	snapshot, _ := o.InspectActor(ref.GetPath())
	require.EqualValues(t, 1, snapshot.Mailbox.User.Pending)
	require.EqualValues(t, 1, snapshot.Mailbox.Continuation.Pending)
	require.True(t, snapshot.Mailbox.Paused)
	require.False(t, snapshot.Mailbox.PauseSourceKnown)
	require.EqualValues(t, 64, snapshot.Async.Capacity)
	task, err := c.Scheduler().Once(ref, time.Hour, 1)
	require.NoError(t, err)
	snapshot, _ = o.InspectActor(ref.GetPath())
	require.EqualValues(t, 1, snapshot.Scheduler.Tasks)
	require.True(t, snapshot.Scheduler.DueKnown)
	require.False(t, snapshot.Scheduler.EarliestDue.IsZero())
	require.Positive(t, snapshot.ErrorCount)
	require.NoError(t, task.Cancel())
	snapshot, _ = o.InspectActor(ref.GetPath())
	require.Zero(t, snapshot.Scheduler.Tasks)
	c.mailbox.Resume()
	require.NoError(t, s.Ask(ref, 1, time.Second).Wait())
}

func TestObservationPressure_AsyncReadyRetainsRunningWorker(t *testing.T) {
	s, o := operationObservedSystem(t)
	handles := make(chan vivid.AsyncRequest, 1)
	started, release := make(chan struct{}), make(chan struct{})
	resumed := make(chan struct{}, 1)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ref, err := s.ActorOf(vivid.ActorFN(func(c vivid.ActorContext) {
		if _, ok := c.Message().(asyncStart); ok {
			h, err := c.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { close(started); <-release; return nil, nil }, func(vivid.ActorContext, vivid.AsyncResult) { resumed <- struct{}{} })
			require.NoError(t, err)
			handles <- h
		}
	}))
	require.NoError(t, err)
	s.Tell(ref, asyncStart{})
	h := receiveRetryResult(t, handles)
	receiveRetryResult(t, started)
	v, _ := s.actorContexts.Load(ref.GetPath())
	c := v.(*Context)
	c.mailbox.Pause()
	require.True(t, h.Cancel())
	p, _ := o.InspectActor(ref.GetPath())
	require.EqualValues(t, 1, p.Async.Pending)
	require.EqualValues(t, 1, p.Async.Running)
	require.EqualValues(t, 1, p.Async.Ready)
	require.True(t, p.Async.RunningKnown)
	require.True(t, p.Async.ReadyKnown)
	c.mailbox.Resume()
	receiveRetryResult(t, resumed)
	p, _ = o.InspectActor(ref.GetPath())
	require.EqualValues(t, 1, p.Async.Pending)
	require.EqualValues(t, 1, p.Async.Running)
	require.Zero(t, p.Async.Ready)
	close(release)
	require.Eventually(t, func() bool {
		p, _ := o.InspectActor(ref.GetPath())
		return p.Async.Pending == 0 && p.Async.Running == 0 && p.Async.Ready == 0
	}, time.Second, time.Millisecond)
}
func TestObservationPressure_TopicLinksAreActualAndBounded(t *testing.T) {
	s, o := observedChannelSystem(t)
	topic := s.Cluster().Topic("fanout")
	subs := make([]vivid.TopicSubscription, 6)
	for i := range subs {
		var err error
		subs[i], err = topic.Subscribe()
		require.NoError(t, err)
		defer subs[i].Close()
	}
	_, err := topic.Publish(context.Background(), &topicTestMessage{})
	require.NoError(t, err)
	var route observability.Event
	for _, e := range o.ReadEvents(observability.Query{Limit: 256}).Events {
		if e.Kind == observability.KindTopic && e.Phase == observability.PhaseRoute {
			route = e
		}
	}
	require.EqualValues(t, 4, route.LinkCount)
	require.EqualValues(t, 2, route.LinksDropped)
	for i := 0; i < int(route.LinkCount); i++ {
		require.Equal(t, route.Context.TraceID, route.Links[i].TraceID)
		require.Equal(t, route.Context.SpanID, route.Links[i].ParentSpanID)
	}
}
