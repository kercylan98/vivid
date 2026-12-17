package mailbox

import (
	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedMailbox_ExecutingCountsAndPauseSystemPriority(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	received := make(chan vivid.Envelop, 8)
	m := NewBoundedMailbox(1, testEnvelopHandler(func(e vivid.Envelop) {
		if e.Message() == "block" {
			entered <- struct{}{}
			<-release
		}
		received <- e
	}), nil)
	require.NoError(t, m.TryEnqueue(NewEnvelop(false, nil, nil, "block")))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	require.ErrorIs(t, m.TryEnqueue(NewEnvelop(false, nil, nil, "full")), vivid.ErrorMailboxOverloaded)
	close(release)
	receiveEnvelop(t, received)
	require.Eventually(t, func() bool { return m.pending.Load() == 0 }, time.Second, time.Millisecond)
	m.Pause()
	require.True(t, m.IsPaused())
	original := NewEnvelop(false, nil, nil, "queued")
	require.NoError(t, m.TryEnqueue(original))
	require.ErrorIs(t, m.TryEnqueue(NewEnvelop(false, nil, nil, "full")), vivid.ErrorMailboxOverloaded)
	require.NoError(t, m.TryEnqueue(NewEnvelop(true, nil, nil, "system")))
	require.Equal(t, "system", receiveEnvelop(t, received).Message())
	m.Resume()
	require.Same(t, original, receiveEnvelop(t, received))
	require.Eventually(t, func() bool { return m.pending.Load() == 0 }, time.Second, time.Millisecond)
}
func TestBoundedMailbox_ConcurrentAdmissionAndRejection(t *testing.T) {
	const capacity = 64
	var accepted, rejected atomic.Int64
	done := make(chan vivid.Envelop, capacity)
	m := NewBoundedMailbox(capacity, testEnvelopHandler(func(e vivid.Envelop) { done <- e }), func(vivid.Envelop) { rejected.Add(1) })
	m.Pause()
	var senders sync.WaitGroup
	for range 16 {
		senders.Go(func() {
			for range 32 {
				if m.TryEnqueue(NewEnvelop(false, nil, nil, 1)) == nil {
					accepted.Add(1)
				}
			}
		})
	}
	senders.Wait()
	require.EqualValues(t, capacity, accepted.Load())
	require.EqualValues(t, capacity, m.pending.Load())
	m.Enqueue(NewEnvelop(false, nil, nil, 2))
	require.EqualValues(t, 1, rejected.Load())
	// 普通队列已满时终止消息仍可排入，恢复后按原顺序到达。
	receivedKill := make(chan struct{})
	m.handler = testEnvelopHandler(func(e vivid.Envelop) {
		if _, ok := e.Message().(*vivid.OnKill); ok {
			close(receivedKill)
		} else {
			done <- e
		}
	})
	m.Enqueue(NewEnvelop(false, nil, nil, &vivid.OnKill{}))
	m.Resume()
	for range capacity {
		receiveEnvelop(t, done)
	}
	select {
	case <-receivedKill:
	case <-time.After(time.Second):
		t.Fatal("kill was blocked by capacity")
	}
}
