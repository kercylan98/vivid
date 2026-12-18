package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/stretchr/testify/require"
)

func TestObservationPressure_RestartAggregatesRetiredWorkers(t *testing.T) {
	s, o := operationObservedSystem(t)
	launched := make(chan *Context, 2)
	started := make(chan struct{}, 2)
	handles := make(chan vivid.AsyncRequest, 2)
	releaseOld, releaseNew := make(chan struct{}), make(chan struct{})
	releases := []chan struct{}{releaseOld, releaseNew}
	defer func() {
		for _, release := range releases {
			select {
			case <-release:
			default:
				close(release)
			}
		}
	}()
	attempt := 0
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch ctx.Message().(type) {
		case *vivid.OnLaunch:
			launched <- ctx.(*Context)
		case asyncStart:
			release := releases[attempt]
			attempt++
			h, err := ctx.Async().Task(time.Hour, func(context.Context) (vivid.Message, error) {
				started <- struct{}{}
				<-release
				return nil, nil
			}, func(vivid.ActorContext, vivid.AsyncResult) {})
			require.NoError(t, err)
			handles <- h
		}
	}), vivid.WithActorAsyncCapacity(1))
	require.NoError(t, err)
	c := receiveRetryResult(t, launched)
	s.Tell(ref, asyncStart{})
	old := receiveRetryResult(t, handles)
	receiveRetryResult(t, started)
	c.mailbox.Enqueue(mailbox.NewEnvelop(true, ref, ref, &RestartMessage{Reason: "pressure restart"}))
	receiveRetryResult(t, launched)
	receiveRetryResult(t, old.Done())
	s.Tell(ref, asyncStart{})
	current := receiveRetryResult(t, handles)
	receiveRetryResult(t, started)
	assertPressure := func(pending, running, ready int64) {
		t.Helper()
		require.Eventually(t, func() bool {
			p, _ := o.InspectActor(ref.GetPath())
			return p.Async.Pending == pending && p.Async.Running == running && p.Async.Ready == ready && int64(p.AsyncPending) == pending
		}, time.Second, time.Millisecond)
	}
	assertPressure(2, 2, 0)
	p, _ := o.InspectActor(ref.GetPath())
	require.EqualValues(t, 1, p.Async.Capacity, "当前epoch额度不限制仍未退出的旧epoch worker")
	c.mailbox.Pause()
	require.True(t, current.Cancel())
	assertPressure(2, 2, 1)
	close(releaseOld)
	assertPressure(1, 1, 1)
	c.mailbox.Resume()
	assertPressure(1, 1, 0)
	close(releaseNew)
	assertPressure(0, 0, 0)
}
