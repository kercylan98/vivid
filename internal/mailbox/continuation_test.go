package mailbox

import (
	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
	"time"
)

type continuationHandler func(vivid.Envelop)

func (fn continuationHandler) HandleEnvelop(e vivid.Envelop) { fn(e) }

func TestAsyncMailbox_PausePriorityAndOrdinaryFairness(t *testing.T) {
	events := make(chan string, 16)
	var m *UnboundedMailbox
	count := 0
	m = NewUnboundedMailbox(4, continuationHandler(func(e vivid.Envelop) {
		value := e.Message().(string)
		events <- value
		if value == "continuation" && count < 4 {
			count++
			m.Enqueue(NewContinuation(nil, nil, "continuation"))
		}
	}))
	m.Pause()
	m.Enqueue(NewEnvelop(false, nil, nil, "ordinary"))
	m.Enqueue(NewContinuation(nil, nil, "continuation"))
	m.Enqueue(NewEnvelop(true, nil, nil, "system"))
	select {
	case value := <-events:
		require.Equal(t, "system", value)
	case <-time.After(time.Second):
		t.Fatal("system blocked")
	}
	select {
	case value := <-events:
		t.Fatalf("pause bypass: %s", value)
	case <-time.After(10 * time.Millisecond):
	}
	m.Resume()
	select {
	case value := <-events:
		require.Equal(t, "continuation", value)
	case <-time.After(time.Second):
		t.Fatal("continuation blocked")
	}
	select {
	case value := <-events:
		require.Equal(t, "ordinary", value)
	case <-time.After(time.Second):
		t.Fatal("ordinary starved")
	}
	for range 4 {
		select {
		case value := <-events:
			require.Equal(t, "continuation", value)
		case <-time.After(time.Second):
			t.Fatal("continuation lost")
		}
	}
}

func TestAsyncMailbox_SuspensionDoesNotUndoExplicitPause(t *testing.T) {
	events := make(chan string, 2)
	var wg sync.WaitGroup
	m := NewUnboundedMailbox(4, continuationHandler(func(e vivid.Envelop) { events <- e.Message().(string); wg.Done() }))
	wg.Add(2)
	m.SetAsyncSuspended(true)
	m.Enqueue(NewEnvelop(false, nil, nil, "ordinary"))
	m.Pause()
	m.Enqueue(NewContinuation(nil, nil, "continuation"))
	m.SetAsyncSuspended(false)
	select {
	case v := <-events:
		t.Fatalf("explicit pause undone: %s", v)
	case <-time.After(10 * time.Millisecond):
	}
	m.Resume()
	wg.Wait()
	require.Equal(t, "continuation", <-events)
	require.Equal(t, "ordinary", <-events)
}
