package mailbox

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

type testQueueObserver struct {
	enqueued func(vivid.Envelop) vivid.Envelop
	started  func(vivid.Envelop)
	finished func(vivid.Envelop)
}

func (o testQueueObserver) Enqueued(e vivid.Envelop) vivid.Envelop {
	if o.enqueued != nil {
		return o.enqueued(e)
	}
	return e
}
func (o testQueueObserver) Started(e vivid.Envelop) {
	if o.started != nil {
		o.started(e)
	}
}
func (o testQueueObserver) Finished(e vivid.Envelop) {
	if o.finished != nil {
		o.finished(e)
	}
}

type observedTestEnvelop struct{ vivid.Envelop }

func (e *observedTestEnvelop) UnwrapEnvelop() vivid.Envelop { return e.Envelop }

func TestMailboxObserver_QueueBoundaries(t *testing.T) {
	for _, fast := range []bool{false, true} {
		t.Run(map[bool]string{false: "envelop", true: "message"}[fast], func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			appendEvent := func(event string) { mu.Lock(); events = append(events, event); mu.Unlock() }
			done := make(chan struct{})
			m := NewUnboundedMailbox(1, testEnvelopHandler(func(e vivid.Envelop) {
				if _, ok := e.(*observedTestEnvelop); !ok {
					t.Error("observer wrapper lost")
				}
				appendEvent("handler")
			}))
			m.SetObserver(testQueueObserver{
				enqueued: func(e vivid.Envelop) vivid.Envelop { appendEvent("enqueue"); return &observedTestEnvelop{e} },
				started:  func(vivid.Envelop) { appendEvent("start") },
				finished: func(vivid.Envelop) { appendEvent("finish"); close(done) },
			})
			if fast {
				EnqueueMessage[vivid.ActorRef](m, nil, nil, "message")
			} else {
				m.Enqueue(NewEnvelop(false, nil, nil, "message"))
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("observer did not finish")
			}
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []string{"enqueue", "start", "handler", "finish"}, events)
		})
	}
}

func TestMailboxObserver_FinishesAfterHandlerPanic(t *testing.T) {
	finished := false
	m := NewUnboundedMailbox(1, testEnvelopHandler(func(vivid.Envelop) { panic("original") }))
	m.SetObserver(testQueueObserver{finished: func(vivid.Envelop) { finished = true }})
	require.PanicsWithValue(t, "original", func() { m.handle(NewEnvelop(false, nil, nil, nil)) })
	require.True(t, finished)
}

func TestMailboxObserver_BoundedAdmissionKeepsWrapperAndReleases(t *testing.T) {
	received := make(chan vivid.Envelop, 2)
	m := NewBoundedMailbox(1, testEnvelopHandler(func(e vivid.Envelop) { received <- e }), nil)
	m.SetObserver(testQueueObserver{enqueued: func(e vivid.Envelop) vivid.Envelop { return &observedTestEnvelop{e} }})
	m.Pause()
	require.NoError(t, m.TryEnqueue(NewEnvelop(false, nil, nil, "first")))
	require.ErrorIs(t, m.TryEnqueue(NewEnvelop(false, nil, nil, "full")), vivid.ErrorMailboxOverloaded)
	m.Resume()
	receivedFirst := receiveEnvelop(t, received)
	require.IsType(t, &observedTestEnvelop{}, receivedFirst)
	require.Equal(t, "first", receivedFirst.Message())
	require.Eventually(t, func() bool { return m.pending.Load() == 0 }, time.Second, time.Millisecond)
	require.NoError(t, m.TryEnqueue(NewEnvelop(false, nil, nil, "second")))
	require.Equal(t, "second", receiveEnvelop(t, received).Message())
	require.Eventually(t, func() bool { return m.pending.Load() == 0 }, time.Second, time.Millisecond)
}

func TestMailboxObserver_ContinuationKeepsPriority(t *testing.T) {
	received := make(chan vivid.Envelop, 3)
	m := NewUnboundedMailbox(1, testEnvelopHandler(func(e vivid.Envelop) { received <- e }))
	m.SetObserver(testQueueObserver{enqueued: func(e vivid.Envelop) vivid.Envelop { return &observedTestEnvelop{e} }})
	m.SetAsyncSuspended(true)
	m.Pause()
	m.Enqueue(NewEnvelop(false, nil, nil, "ordinary"))
	m.Enqueue(NewContinuation(nil, nil, "continuation"))
	m.Enqueue(NewEnvelop(true, nil, nil, "system"))
	require.Equal(t, "system", receiveEnvelop(t, received).Message())
	m.Resume()
	continuation := receiveEnvelop(t, received)
	require.Equal(t, "continuation", continuation.Message())
	require.True(t, IsContinuation(continuation))
	select {
	case <-received:
		t.Fatal("ordinary message bypassed async suspension")
	case <-time.After(10 * time.Millisecond):
	}
	m.SetAsyncSuspended(false)
	require.Equal(t, "ordinary", receiveEnvelop(t, received).Message())
}

func TestMailboxObserver_ReceiveReceiptSurvivesWrappersAndTransfer(t *testing.T) {
	m := NewUnboundedMailbox(1, nil)
	budget := NewReceiveBudget(1, 20, 1, 20)
	reserved, err := m.ReserveReceive(NewEnvelop(false, nil, nil, "old"), 12, budget)
	require.NoError(t, err)
	wrapped := &observedTestEnvelop{&admittedEnvelop{reserved}}
	require.True(t, IsReceived(wrapped))
	transferred := &observedTestEnvelop{TransferReceived(wrapped, NewEnvelop(false, nil, nil, "new"))}
	require.True(t, IsReceived(transferred))
	ReleaseReceived(transferred)
	ReleaseReceived(wrapped)
	require.Zero(t, budget.count)
	require.Zero(t, budget.bytes)
	_, err = m.ReserveReceive(NewEnvelop(false, nil, nil, nil), 20, budget)
	require.NoError(t, err)
	m.CloseReceive()
}

func TestMailboxObserver_WrapperTraversalIsBounded(t *testing.T) {
	cycle := &observedTestEnvelop{}
	cycle.Envelop = cycle
	require.False(t, IsContinuation(cycle))
	require.False(t, IsReceived(cycle))
	ReleaseReceived(cycle)
	m := NewBoundedMailbox(1, testEnvelopHandler(func(e vivid.Envelop) { require.Same(t, cycle, e) }), nil)
	m.HandleEnvelop(cycle)
	require.Zero(t, m.pending.Load())
}

func TestMailboxObserver_ConcurrentEnqueue(t *testing.T) {
	const producers, messages = 8, 256
	var enqueued, started, handled, finished atomic.Int64
	var done sync.WaitGroup
	done.Add(producers * messages)
	m := NewUnboundedMailbox(4, testEnvelopHandler(func(vivid.Envelop) { handled.Add(1) }))
	m.SetObserver(testQueueObserver{
		enqueued: func(e vivid.Envelop) vivid.Envelop { enqueued.Add(1); return &observedTestEnvelop{e} },
		started:  func(vivid.Envelop) { started.Add(1) },
		finished: func(vivid.Envelop) { finished.Add(1); done.Done() },
	})
	var senders sync.WaitGroup
	for producer := range producers {
		senders.Go(func() {
			for index := range messages {
				if producer%2 == 0 {
					m.Enqueue(NewEnvelop(false, nil, nil, index))
				} else {
					EnqueueMessage[vivid.ActorRef](m, nil, nil, index)
				}
			}
		})
	}
	senders.Wait()
	completed := make(chan struct{})
	go func() { done.Wait(); close(completed) }()
	select {
	case <-completed:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent delivery did not finish")
	}
	require.EqualValues(t, producers*messages, enqueued.Load())
	require.Equal(t, enqueued.Load(), started.Load())
	require.Equal(t, enqueued.Load(), handled.Load())
	require.Equal(t, enqueued.Load(), finished.Load())
}
