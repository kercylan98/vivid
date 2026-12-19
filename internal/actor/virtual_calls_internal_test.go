package actor

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func newVirtualCallsSystem(t *testing.T, receive vivid.Behavior) *System {
	t.Helper()
	s := NewSystem(withVirtualActorForTest("worker", virtualActorTestFactory(func(string, string) vivid.Actor { return vivid.ActorFN(receive) })))
	require.NoError(t, s.Start())
	t.Cleanup(func() {
		if !s.requestsStopped() {
			require.NoError(t, s.Stop(3*time.Second))
		}
	})
	return s
}

func waitVirtualCallsReleased(t *testing.T, s *System) {
	t.Helper()
	require.Eventually(t, func() bool {
		s.cluster.callsMu.Lock()
		defer s.cluster.callsMu.Unlock()
		return len(s.cluster.callStreams) == 0 && s.cluster.virtualCalls.Load() == 0
	}, time.Second, time.Millisecond)
}

func TestVirtualCalls_SequentialAdmissionAndBounds(t *testing.T) {
	entered := make(chan int, 4)
	resume := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	defer unblock()
	s := newVirtualCallsSystem(t, func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(int); ok {
			entered <- value
			if value == 1 {
				<-resume
			}
			ctx.Reply(value)
		}
	})
	stream, err := s.VirtualCalls(virtualRefForTest("worker", "one"), vivid.VirtualCallOptions{Capacity: 2})
	require.NoError(t, err)
	defer stream.Close()
	first := stream.Call(context.Background(), 1)
	require.Equal(t, 1, receiveRetryResult(t, entered))
	second := stream.Call(context.Background(), 2)
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(stream.Call(context.Background(), 3).Wait()))
	require.Empty(t, entered, "上一请求未应答时不发送下一请求")
	unblock()
	value, err := first.Result()
	require.NoError(t, err)
	require.Equal(t, 1, value)
	require.NoError(t, second.Wait())
	require.Equal(t, 2, receiveRetryResult(t, entered))
	waitVirtualCallsReleased(t, s)
	require.NoError(t, stream.Call(context.Background(), 4).Wait(), "空闲流可继续使用")
	require.Equal(t, 4, receiveRetryResult(t, entered))
	waitVirtualCallsReleased(t, s)
}

func TestVirtualCalls_CancelQueuedAndUnknownStopsFollowing(t *testing.T) {
	entered := make(chan int, 4)
	s := newVirtualCallsSystem(t, func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(int); ok {
			entered <- value
		}
	})
	stream, err := s.VirtualCalls(virtualRefForTest("worker", "one"))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	first := stream.Call(ctx, 1)
	require.Equal(t, 1, receiveRetryResult(t, entered))
	queuedCtx, cancelQueued := context.WithCancel(context.Background())
	queued := stream.Call(queuedCtx, 2)
	cancelQueued()
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(queued.Wait()))
	next := stream.Call(context.Background(), 3)
	cancel()
	require.Equal(t, vivid.RequestOutcomeUnknown, vivid.RequestOutcomeOf(first.Wait()))
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(next.Wait()))
	require.ErrorIs(t, stream.Call(context.Background(), 4).Wait(), vivid.ErrorVirtualCallStreamClosed)
	waitVirtualCallsReleased(t, s)
	require.Empty(t, entered, "取消在途请求后不继续发送队列")
}

func TestVirtualCalls_SystemStopClosesNoDeadlineCalls(t *testing.T) {
	entered := make(chan struct{}, 1)
	s := newVirtualCallsSystem(t, func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			entered <- struct{}{}
		}
	})
	stream, err := s.VirtualCalls(virtualRefForTest("worker", "one"))
	require.NoError(t, err)
	active := stream.Call(context.Background(), 1)
	receiveRetryResult(t, entered)
	pending := stream.Call(context.Background(), 2)
	require.NoError(t, s.Stop(time.Second))
	s.cluster.callsMu.Lock()
	require.Empty(t, s.cluster.callStreams, "Stop 返回前流调度已退出")
	s.cluster.callsMu.Unlock()
	require.Zero(t, s.cluster.virtualCalls.Load())
	require.Equal(t, vivid.RequestOutcomeUnknown, vivid.RequestOutcomeOf(active.Wait()))
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(pending.Wait()))
	waitVirtualCallsReleased(t, s)
}

func TestVirtualCalls_ConcurrentCancelAndClose(t *testing.T) {
	var received atomic.Int32
	s := newVirtualCallsSystem(t, func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			received.Add(1)
			ctx.Reply(1)
		}
	})
	for range 20 {
		stream, err := s.VirtualCalls(virtualRefForTest("worker", "one"))
		require.NoError(t, err)
		var work sync.WaitGroup
		for range 20 {
			work.Go(func() {
				ctx, cancel := context.WithCancel(context.Background())
				call := stream.Call(ctx, 1)
				cancel()
				call.Close(context.Canceled)
				_ = call.Wait()
			})
		}
		work.Go(stream.Close)
		work.Wait()
	}
	waitVirtualCallsReleased(t, s)
}

func TestVirtualCalls_ValidationAndRejectedContinue(t *testing.T) {
	s := newVirtualCallsSystem(t, func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(int); ok {
			if value == 1 {
				ctx.Reply(vivid.ErrorRequestRejected)
			} else {
				ctx.Reply(value)
			}
		}
	})
	for _, options := range [][]vivid.VirtualCallOptions{{{Capacity: -1}}, {{Capacity: 1025}}, {{}, {}}} {
		_, err := s.VirtualCalls(virtualRefForTest("worker", "one"), options...)
		require.Error(t, err)
	}
	_, err := s.VirtualCalls(nil)
	require.Error(t, err)
	_, err = s.VirtualCalls(s.Ref())
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument, "普通物理引用不能创建虚拟调用流")
	stream, err := s.VirtualCalls(virtualRefForTest("worker", "one"))
	require.NoError(t, err)
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(stream.Call(nil, 1).Wait()))
	require.ErrorIs(t, stream.Call(context.Background(), 1).Wait(), vivid.ErrorRequestRejected)
	require.NoError(t, stream.Call(context.Background(), 2).Wait())
	stream.Close()
	require.True(t, errors.Is(stream.Call(context.Background(), 3).Wait(), vivid.ErrorVirtualCallStreamClosed))
	waitVirtualCallsReleased(t, s)
}

func TestVirtualCalls_SystemCapacityAcrossHandles(t *testing.T) {
	entered := make(chan struct{}, 2)
	s := newVirtualCallsSystem(t, func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			entered <- struct{}{}
		}
	})
	stream, err := s.VirtualCalls(virtualRefForTest("worker", "one"), vivid.VirtualCallOptions{Capacity: virtualCallSystemLimit})
	require.NoError(t, err)
	calls := make([]vivid.Future[vivid.Message], virtualCallSystemLimit)
	calls[0] = stream.Call(context.Background(), 0)
	receiveRetryResult(t, entered)
	for i := 1; i < len(calls); i++ {
		calls[i] = stream.Call(context.Background(), i)
	}
	other, err := s.VirtualCalls(virtualRefForTest("worker", "two"))
	require.NoError(t, err)
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(other.Call(context.Background(), 1).Wait()))
	calls[len(calls)-1].Close(context.Canceled)
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(calls[len(calls)-1].Wait()))
	accepted := other.Call(context.Background(), 1)
	receiveRetryResult(t, entered)
	other.Close()
	stream.Close()
	require.Equal(t, vivid.RequestOutcomeUnknown, vivid.RequestOutcomeOf(accepted.Wait()))
	for _, call := range calls {
		require.Error(t, call.Wait())
	}
	waitVirtualCallsReleased(t, s)
}

func TestVirtualCalls_TCPAcrossOwnershipMigration(t *testing.T) {
	address := admissionSystemAddress(t)
	options := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	seen := make(chan string, 8)
	provider := withVirtualActorForTest("worker", virtualActorTestFactory(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			if payload, ok := ctx.Message().(*Ref); ok {
				seen <- payload.GetPath()
				ctx.Reply(ctx.Ref())
			}
		})
	}))
	firstOwner := publicVirtualSystem(t, address, testCoordinationOption(options), testVirtualRoutingOption(virtualClusterTestOptions{FirstCandidates: map[string]string{"worker": address}}), provider)
	waitCoordinationLeader(t, firstOwner)
	secondAddress := admissionSystemAddress(t)
	secondOwner := publicVirtualSystem(t, secondAddress, testVirtualRoutingOption(virtualClusterTestOptions{GroupID: options.GroupID, Members: options.Members, FirstCandidates: map[string]string{"worker": secondAddress}}), provider)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), testVirtualRoutingOption(virtualClusterTestOptions{GroupID: options.GroupID, Members: options.Members, FirstCandidates: map[string]string{"worker": address}}))
	waitVirtualControlReady(t, firstOwner, secondOwner, caller)
	stream, err := caller.VirtualCalls(virtualRefForTest("worker", "one"))
	require.NoError(t, err)
	defer stream.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var physical vivid.ActorRef
	for _, name := range []string{"one", "two", "three"} {
		payload, err := caller.CreateRef(caller.Ref().GetAddress(), "/"+name)
		require.NoError(t, err)
		value, err := stream.Call(ctx, payload).Result()
		require.NoError(t, err)
		physical = value.(vivid.ActorRef)
		require.Equal(t, "/"+name, receiveRetryResult(t, seen))
	}
	firstOwner.Kill(physical, false, "test migration")
	require.Eventually(t, func() bool {
		v := firstOwner.virtualCoordinator
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.entries[virtualKey{"worker", "one"}] == nil
	}, 2*time.Second, time.Millisecond)
	_, err = secondOwner.Ask(virtualRefForTest("worker", "one"), secondOwner.Ref(), 2*time.Second).Result()
	require.NoError(t, err)
	receiveRetryResult(t, seen)
	for _, name := range []string{"four", "five", "six"} {
		payload, err := caller.CreateRef(caller.Ref().GetAddress(), "/"+name)
		require.NoError(t, err)
		value, err := stream.Call(ctx, payload).Result()
		require.NoError(t, err)
		require.Equal(t, secondAddress, value.(vivid.ActorRef).GetAddress())
		require.Equal(t, "/"+name, receiveRetryResult(t, seen))
	}
	waitVirtualCallsReleased(t, caller)
}

func TestVirtualCalls_DeadlineIncludesQueueAndResponse(t *testing.T) {
	entered := make(chan int, 2)
	s := newVirtualCallsSystem(t, func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(int); ok {
			entered <- value
		}
	})
	stream, err := s.VirtualCalls(virtualRefForTest("worker", "one"))
	require.NoError(t, err)
	active := stream.Call(context.Background(), 1)
	require.Equal(t, 1, receiveRetryResult(t, entered))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	queued := stream.Call(ctx, 2)
	require.ErrorIs(t, queued.Wait(), context.DeadlineExceeded)
	require.Equal(t, vivid.RequestOutcomeRejected, vivid.RequestOutcomeOf(queued.Wait()))
	stream.Close()
	require.Equal(t, vivid.RequestOutcomeUnknown, vivid.RequestOutcomeOf(active.Wait()))
	waitVirtualCallsReleased(t, s)
}
