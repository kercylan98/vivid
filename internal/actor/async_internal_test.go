package actor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/stretchr/testify/require"
)

type asyncStart struct{}
type asyncPing struct{}
type asyncInvoke func(vivid.ActorContext)

func TestAsync_RequestCorrelationAndReentrancy(t *testing.T) {
	for _, reentrant := range []bool{true, false} {
		t.Run(map[bool]string{true: "reentrant", false: "nonreentrant"}[reentrant], func(t *testing.T) {
			s := deliveryTestSystem(t)
			requests := make(chan vivid.DeferredReply, 4)
			target, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(int); ok {
					r, err := ctx.Async().DeferReply(time.Second)
					if err == nil {
						requests <- r
					}
				}
			}))
			require.NoError(t, err)
			admitted := make(chan []vivid.AsyncRequest, 1)
			results := make(chan vivid.AsyncResult, 2)
			ping := make(chan struct{}, 1)
			var active atomic.Int32
			owner, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				require.Equal(t, int32(1), active.Add(1))
				defer active.Add(-1)
				switch ctx.Message().(type) {
				case asyncStart:
					handles := make([]vivid.AsyncRequest, 2)
					for i := range handles {
						h, err := ctx.Async().Request(target, i, func(ctx vivid.ActorContext, r vivid.AsyncResult) {
							require.Equal(t, int32(1), active.Add(1))
							defer active.Add(-1)
							require.True(t, ctx.Sender().Equals(s.Ref()))
							results <- r
						}, time.Second)
						require.NoError(t, err)
						handles[i] = h
					}
					admitted <- handles
				case asyncPing:
					ping <- struct{}{}
				}
			}), vivid.WithActorAsyncReentrancy(reentrant), vivid.WithActorMailboxCapacity(2))
			require.NoError(t, err)
			s.Tell(owner, asyncStart{})
			handles := receiveRetryResult(t, admitted)
			one, two := receiveRetryResult(t, requests), receiveRetryResult(t, requests)
			s.Tell(owner, asyncPing{})
			if reentrant {
				receiveRetryResult(t, ping)
			} else {
				select {
				case <-ping:
					t.Fatal("普通消息越过异步等待")
				case <-time.After(20 * time.Millisecond):
				}
			}
			require.NoError(t, two.Reply(20))
			second := receiveRetryResult(t, results)
			require.Equal(t, handles[1].ID(), second.ID)
			require.Equal(t, 20, second.Message)
			if !reentrant {
				select {
				case <-ping:
					t.Fatal("另一个请求仍在等待")
				case <-time.After(20 * time.Millisecond):
				}
			}
			require.NoError(t, one.Reply(10))
			first := receiveRetryResult(t, results)
			require.Equal(t, handles[0].ID(), first.ID)
			if !reentrant {
				receiveRetryResult(t, ping)
			}
		})
	}
}

func TestAsync_CapacityIncludesReadyContinuationsAndRunningTasks(t *testing.T) {
	s := deliveryTestSystem(t)
	ready := make(chan *Context, 1)
	handles := make(chan vivid.AsyncRequest, 1)
	completed := make(chan vivid.AsyncResult, 2)
	started, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	owner, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch msg := ctx.Message().(type) {
		case *vivid.OnLaunch:
			ready <- ctx.(*Context)
		case asyncStart:
			h, err := ctx.Async().Task(30*time.Millisecond, func(ctx context.Context) (vivid.Message, error) {
				close(started)
				defer close(exited)
				if _, ok := ctx.Deadline(); !ok {
					return nil, errors.New("missing deadline")
				}
				<-release
				return 42, nil
			}, func(ctx vivid.ActorContext, r vivid.AsyncResult) { completed <- r })
			require.NoError(t, err)
			handles <- h
		case asyncInvoke:
			msg(ctx)
		}
	}), vivid.WithActorAsyncCapacity(1), vivid.WithActorMailboxCapacity(2))
	require.NoError(t, err)
	ctx := receiveRetryResult(t, ready)
	s.Tell(owner, asyncStart{})
	h := receiveRetryResult(t, handles)
	receiveRetryResult(t, started)
	ctx.mailbox.Pause()
	receiveRetryResult(t, h.Done())
	require.ErrorIs(t, h.Err(), vivid.ErrorFutureTimeout)
	require.Equal(t, 1, ctx.Async().Stats().Pending)
	select {
	case <-completed:
		t.Fatal("续接越过显式暂停")
	default:
	}
	ctx.mailbox.Resume()
	result := receiveRetryResult(t, completed)
	require.ErrorIs(t, result.Error, vivid.ErrorFutureTimeout)
	// 即使超时续接已运行，不响应取消的任务仍占额度，不能反复超时扩张协程。
	checked := make(chan error, 1)
	s.Tell(owner, asyncInvoke(func(ctx vivid.ActorContext) {
		_, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { return nil, nil }, func(vivid.ActorContext, vivid.AsyncResult) {})
		checked <- err
	}))
	require.ErrorIs(t, receiveRetryResult(t, checked), vivid.ErrorAsyncOverloaded)
	unblock()
	receiveRetryResult(t, exited)
	require.Eventually(t, func() bool { return ctx.Async().Stats().Pending == 0 }, time.Second, time.Millisecond)
	select {
	case extra := <-completed:
		t.Fatalf("late task result: %+v", extra)
	default:
	}

}

func TestAsync_CancelAndCallbackQueueHoldAdmission(t *testing.T) {
	s := deliveryTestSystem(t)
	ready := make(chan *Context, 1)
	handles := make(chan vivid.AsyncRequest, 1)
	results := make(chan vivid.AsyncResult, 1)
	target, err := s.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}))
	require.NoError(t, err)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch m := ctx.Message().(type) {
		case *vivid.OnLaunch:
			ready <- ctx.(*Context)
		case asyncStart:
			h, err := ctx.Async().Request(target, 1, func(ctx vivid.ActorContext, r vivid.AsyncResult) { results <- r }, 0)
			require.NoError(t, err)
			handles <- h
		case asyncInvoke:
			m(ctx)
		}
	}), vivid.WithActorAsyncCapacity(1), vivid.WithActorAsyncReentrancy(false))
	require.NoError(t, err)
	ctx := receiveRetryResult(t, ready)
	s.Tell(ref, asyncStart{})
	h := receiveRetryResult(t, handles)
	ctx.mailbox.Pause()
	require.True(t, h.Cancel())
	require.False(t, h.Cancel())
	require.ErrorIs(t, h.Err(), context.Canceled)
	require.Equal(t, 1, ctx.Async().Stats().Pending)
	ctx.mailbox.Resume()
	r := receiveRetryResult(t, results)
	require.Equal(t, h.ID(), r.ID)
	require.ErrorIs(t, r.Error, context.Canceled)
	require.Eventually(t, func() bool { return ctx.Async().Stats().Pending == 0 }, time.Second, time.Millisecond)
}

func TestAsync_DeferredReplyTCPAndOnce(t *testing.T) {
	a, b := deliveryTestSystem(t), deliveryTestSystem(t)
	replies := make(chan vivid.DeferredReply, 1)
	ping := make(chan struct{}, 1)
	ref, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch ctx.Message().(type) {
		case *topicTestMessage:
			r, err := ctx.Async().DeferReply(time.Second)
			require.NoError(t, err)
			replies <- r
		case asyncPing:
			ping <- struct{}{}
		}
	}))
	require.NoError(t, err)
	request := a.Ask(ref, &topicTestMessage{Value: 8}, time.Second)
	r := receiveRetryResult(t, replies)
	b.Tell(ref, asyncPing{})
	receiveRetryResult(t, ping)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if r.Reply(&topicTestMessage{Value: 16}) == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	require.Equal(t, int32(1), wins.Load())
	result, err := request.Result()
	require.NoError(t, err)
	require.Equal(t, 16, result.(*topicTestMessage).Value)
	receiveRetryResult(t, r.Done())
}

func TestAsync_DeferredTimeoutAndActorCleanup(t *testing.T) {
	for _, terminate := range []bool{false, true} {
		t.Run(map[bool]string{false: "timeout", true: "termination"}[terminate], func(t *testing.T) {
			s := deliveryTestSystem(t)
			replies := make(chan vivid.DeferredReply, 1)
			ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(int); ok {
					duration := 30 * time.Millisecond
					if terminate {
						duration = time.Second
					}
					r, err := ctx.Async().DeferReply(duration)
					require.NoError(t, err)
					replies <- r
				}
			}))
			require.NoError(t, err)
			request := s.Ask(ref, 1, time.Second)
			r := receiveRetryResult(t, replies)
			if terminate {
				s.Kill(ref, true)
			}
			if terminate {
				require.ErrorIs(t, request.Wait(), vivid.ErrorActorDeaded)
			} else {
				require.ErrorIs(t, request.Wait(), vivid.ErrorFutureTimeout)
			}
			receiveRetryResult(t, r.Done())
			require.Error(t, r.Reply(2))
			require.Eventually(t, func() bool { return s.asyncPending.Load() == 0 }, time.Second, time.Millisecond)
		})
	}
}

func TestAsync_RestartDropsOldContinuationAndHandles(t *testing.T) {
	s := deliveryTestSystem(t)
	ready := make(chan *Context, 2)
	old := make(chan vivid.ActorAsync, 1)
	handles := make(chan vivid.AsyncRequest, 1)
	called := make(chan struct{}, 2)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch ctx.Message().(type) {
		case *vivid.OnLaunch:
			ready <- ctx.(*Context)
		case asyncPing:
			ctx.Reply(true)
		case asyncStart:
			old <- ctx.Async()
			h, err := ctx.Async().Task(time.Second, func(ctx context.Context) (vivid.Message, error) { <-ctx.Done(); return nil, ctx.Err() }, func(vivid.ActorContext, vivid.AsyncResult) { called <- struct{}{} })
			require.NoError(t, err)
			handles <- h
		}
	}), vivid.WithActorAsyncReentrancy(false))
	require.NoError(t, err)
	ctx := receiveRetryResult(t, ready)
	s.Tell(ref, asyncStart{})
	a := receiveRetryResult(t, old)
	h := receiveRetryResult(t, handles)
	ctx.mailbox.Enqueue(mailbox.NewEnvelop(true, ref, ref, &RestartMessage{Reason: "async test"}))
	receiveRetryResult(t, ready)
	receiveRetryResult(t, h.Done())
	require.ErrorIs(t, h.Err(), vivid.ErrorAsyncClosed)
	_, err = a.Task(time.Second, func(context.Context) (vivid.Message, error) { t.Error("stale task started"); return nil, nil }, func(vivid.ActorContext, vivid.AsyncResult) {})
	require.ErrorIs(t, err, vivid.ErrorAsyncClosed)
	select {
	case <-called:
		t.Fatal("旧实例续接在重启后执行")
	case <-time.After(20 * time.Millisecond):
	}
	// 新实例不继承旧异步等待的暂停状态。
	check := s.Ask(ref, asyncPing{}, time.Second)
	require.NoError(t, check.Wait())
	require.Eventually(t, func() bool { return s.asyncPending.Load() == 0 }, time.Second, time.Millisecond)
}

func TestAsync_TaskPanicAndNodeLimit(t *testing.T) {
	s := deliveryTestSystem(t)
	results := make(chan vivid.AsyncResult, 1)
	checks := make(chan error, 1)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch m := ctx.Message().(type) {
		case asyncInvoke:
			m(ctx)
		case asyncStart:
			_, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { panic("task fault") }, func(ctx vivid.ActorContext, r vivid.AsyncResult) { results <- r })
			require.NoError(t, err)
		}
	}))
	require.NoError(t, err)
	s.Tell(ref, asyncStart{})
	require.ErrorIs(t, receiveRetryResult(t, results).Error, vivid.ErrorFutureUnexpected)
	require.Eventually(t, func() bool { return s.asyncPending.Load() == 0 }, time.Second, time.Millisecond)
	s.asyncPending.Store(asyncNodeCapacity)
	s.Tell(ref, asyncInvoke(func(ctx vivid.ActorContext) {
		_, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { t.Error("rejected task started"); return nil, nil }, func(vivid.ActorContext, vivid.AsyncResult) {})
		checks <- err
	}))
	require.ErrorIs(t, receiveRetryResult(t, checks), vivid.ErrorAsyncOverloaded)
	s.asyncPending.Store(0)
}

func TestAsync_AdmissionRejectsBeforeDispatchAndSharesReplyBudget(t *testing.T) {
	s := deliveryTestSystem(t)
	called := make(chan struct{}, 2)
	checks := make(chan error, 1)
	replies := make(chan vivid.DeferredReply, 1)
	target, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); ok {
			called <- struct{}{}
		}
	}))
	require.NoError(t, err)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(int); !ok {
			return
		}
		reply, err := ctx.Async().DeferReply(time.Second)
		require.NoError(t, err)
		replies <- reply
		_, err = ctx.Async().Request(target, 1, func(vivid.ActorContext, vivid.AsyncResult) {})
		checks <- err
	}), vivid.WithActorAsyncCapacity(1))
	require.NoError(t, err)
	wait := s.Ask(ref, 1, time.Second)
	reply := receiveRetryResult(t, replies)
	require.ErrorIs(t, receiveRetryResult(t, checks), vivid.ErrorAsyncOverloaded)
	require.NoError(t, reply.Reply(true))
	require.NoError(t, wait.Wait())
	select {
	case <-called:
		t.Fatal("rejected request dispatched")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestAsync_CustomMailboxAndInvalidOptions(t *testing.T) {
	s := deliveryTestSystem(t)
	checks := make(chan error, 2)
	for _, capacity := range []int{-1, 32769} {
		_, err := s.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}), vivid.WithActorAsyncCapacity(capacity))
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	ref, err := s.ActorOf(&customAdmissionActor{vivid.ActorFN(func(ctx vivid.ActorContext) {
		if ctx.Message() != 1 {
			return
		}
		_, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { t.Error("unsupported task started"); return nil, nil }, func(vivid.ActorContext, vivid.AsyncResult) {})
		checks <- err
		r, err := ctx.Async().DeferReply(time.Second)
		checks <- err
		if err == nil {
			_ = r.Reply(true)
		}
	})})
	require.NoError(t, err)
	require.NoError(t, s.Ask(ref, 1, time.Second).Wait())
	require.ErrorIs(t, receiveRetryResult(t, checks), vivid.ErrorAsyncMailboxUnsupported)
	require.NoError(t, receiveRetryResult(t, checks))
}

func TestAsync_VirtualIdleRetainsPendingAndBoundedContinuation(t *testing.T) {
	ready := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var launches atomic.Int32
	s := newVirtualTestSystem(t, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.NewFixedOptionActor(vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch ctx.Message().(type) {
			case *vivid.OnLaunch:
				launches.Add(1)
			case asyncStart:
				_, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { ready <- struct{}{}; <-release; return true, nil }, func(ctx vivid.ActorContext, r vivid.AsyncResult) { ctx.Reply(r.Message) })
				require.NoError(t, err)
			case asyncPing:
				ctx.Reply(true)
			}
		}), vivid.WithActorAsyncReentrancy(false), vivid.WithActorMailboxCapacity(1))
	}), vivid.VirtualActorOptions{IdleTimeout: 15 * time.Millisecond})
	ref := s.Cluster().VirtualRef("worker", "async")
	wait := s.Ask(ref, asyncStart{}, time.Second)
	receiveRetryResult(t, ready)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(1), launches.Load())
	m := waitVirtualMailbox(t, s.System, "async")
	s.virtualCoordinator.mu.Lock()
	closing := m.closing
	s.virtualCoordinator.mu.Unlock()
	require.False(t, closing, "等待异步续接不能被空闲钝化")
	// 占满普通额度，续接仍可通过自己已预留的额度执行。
	ping := s.Ask(ref, asyncPing{}, time.Second)
	unblock()
	require.NoError(t, wait.Wait())
	require.NoError(t, ping.Wait())
}

func TestAsync_VirtualOwnershipFencesCompletion(t *testing.T) {
	var conflict atomic.Bool
	var callbacks atomic.Int32
	ready := make(chan struct{}, 1)
	finished := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s := newExecutionTestSystem(t, func(context.Context, clusterstore.VirtualOwnership) error {
		if conflict.Load() {
			return clusterstore.ErrVirtualOwnershipConflict
		}
		return nil
	}, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.NewFixedOptionActor(vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch ctx.Message().(type) {
			case asyncStart:
				_, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { ready <- struct{}{}; <-release; return true, nil }, func(vivid.ActorContext, vivid.AsyncResult) { callbacks.Add(1) })
				require.NoError(t, err)
				ctx.Reply(true)
			case *vivid.OnKilled:
				finished <- struct{}{}
			}
		}), vivid.WithActorAsyncReentrancy(false))
	}), 1, time.Second)
	require.NoError(t, s.Ask(s.Cluster().VirtualRef("worker", "async"), asyncStart{}, time.Second).Wait())
	receiveRetryResult(t, ready)
	conflict.Store(true)
	unblock()
	receiveRetryResult(t, finished)
	require.Zero(t, callbacks.Load())
	require.Eventually(t, func() bool { return s.asyncPending.Load() == 0 }, time.Second, time.Millisecond)
}

func TestAsync_CallbackPanicUsesSupervision(t *testing.T) {
	s := deliveryTestSystem(t)
	decisions := make(chan vivid.Message, 1)
	checked := make(chan struct{}, 1)
	strategy := vivid.OneForOneStrategy(vivid.SupervisionStrategyDecisionMakerFN(func(ctx vivid.SupervisionContext) (vivid.SupervisionDecision, string) {
		decisions <- ctx.Fault()
		return vivid.SupervisionDecisionResume, "async continuation"
	}))
	parent, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if ctx.Message() != 1 {
			return
		}
		child, err := ctx.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch ctx.Message().(type) {
			case asyncStart:
				_, err := ctx.Async().Task(time.Second, func(context.Context) (vivid.Message, error) { return true, nil }, func(vivid.ActorContext, vivid.AsyncResult) { panic("callback fault") })
				require.NoError(t, err)
			case asyncPing:
				checked <- struct{}{}
			}
		}), vivid.WithActorAsyncReentrancy(false))
		require.NoError(t, err)
		ctx.Reply(child)
	}), vivid.WithActorSupervisionStrategy(strategy))
	require.NoError(t, err)
	child, err := s.Ask(parent, 1, time.Second).Result()
	require.NoError(t, err)
	s.Tell(child.(vivid.ActorRef), asyncStart{})
	require.Equal(t, "callback fault", receiveRetryResult(t, decisions))
	s.Tell(child.(vivid.ActorRef), asyncPing{})
	receiveRetryResult(t, checked)
}

func TestAsync_TCPRequestCancellationDoesNotRepeatBusiness(t *testing.T) {
	a, b := deliveryTestSystem(t), deliveryTestSystem(t)
	replies := make(chan vivid.DeferredReply, 1)
	handles := make(chan vivid.AsyncRequest, 1)
	results := make(chan vivid.AsyncResult, 2)
	var deliveries atomic.Int32
	target, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(*topicTestMessage); ok {
			deliveries.Add(1)
			r, err := ctx.Async().DeferReply(time.Second)
			require.NoError(t, err)
			replies <- r
		}
	}))
	require.NoError(t, err)
	owner, err := a.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if ctx.Message() != 1 {
			return
		}
		h, err := ctx.Async().Request(target, &topicTestMessage{Value: 1}, func(ctx vivid.ActorContext, result vivid.AsyncResult) { results <- result; ctx.Reply(result.Error) }, time.Second)
		require.NoError(t, err)
		handles <- h
	}))
	require.NoError(t, err)
	wait := a.Ask(owner, 1, time.Second)
	h := receiveRetryResult(t, handles)
	r := receiveRetryResult(t, replies)
	require.True(t, h.Cancel())
	result := receiveRetryResult(t, results)
	require.Equal(t, h.ID(), result.ID)
	require.ErrorIs(t, result.Error, context.Canceled)
	require.ErrorIs(t, wait.Wait(), context.Canceled)
	require.NoError(t, r.Reply(&topicTestMessage{Value: 2}))
	require.Equal(t, int32(1), deliveries.Load())
	select {
	case extra := <-results:
		t.Fatalf("late response repeated continuation: %+v", extra)
	case <-time.After(25 * time.Millisecond):
	}
}

func TestAsync_RequestTimeoutAndStopWhileNonReentrant(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "timeout", true: "stop"}[stop], func(t *testing.T) {
			s := deliveryTestSystem(t)
			handles := make(chan vivid.AsyncRequest, 1)
			results := make(chan vivid.AsyncResult, 1)
			tasksExited := make(chan struct{}, 1)
			target, err := s.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}))
			require.NoError(t, err)
			ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if ctx.Message() != 1 {
					return
				}
				var h vivid.AsyncRequest
				if stop {
					h, err = ctx.Async().Task(time.Hour, func(ctx context.Context) (vivid.Message, error) {
						<-ctx.Done()
						tasksExited <- struct{}{}
						return nil, ctx.Err()
					}, func(ctx vivid.ActorContext, r vivid.AsyncResult) { results <- r })
				} else {
					h, err = ctx.Async().Request(target, 1, func(ctx vivid.ActorContext, r vivid.AsyncResult) { results <- r }, 25*time.Millisecond)
				}
				require.NoError(t, err)
				handles <- h
			}), vivid.WithActorAsyncReentrancy(false), vivid.WithActorMailboxCapacity(1))
			require.NoError(t, err)
			s.Tell(ref, 1)
			h := receiveRetryResult(t, handles)
			if stop {
				require.NoError(t, s.Stop(2*time.Second))
				receiveRetryResult(t, h.Done())
				require.ErrorIs(t, h.Err(), vivid.ErrorAsyncClosed)
				require.Eventually(t, func() bool { return s.asyncPending.Load() == 0 }, time.Second, time.Millisecond)
				select {
				case <-results:
					t.Fatal("shutdown continuation executed")
				default:
				}
			} else {
				require.ErrorIs(t, receiveRetryResult(t, results).Error, vivid.ErrorFutureTimeout)
			}
		})
	}
}

func TestAsync_TaskContextDistinguishesDeadlineAndCancel(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancel"}[cancel], func(t *testing.T) {
			s := deliveryTestSystem(t)
			handles := make(chan vivid.AsyncRequest, 1)
			started := make(chan struct{}, 1)
			causes := make(chan error, 1)
			results := make(chan vivid.AsyncResult, 1)
			ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if ctx.Message() != 1 {
					return
				}
				timeout := 20 * time.Millisecond
				if cancel {
					timeout = time.Second
				}
				h, err := ctx.Async().Task(timeout, func(ctx context.Context) (vivid.Message, error) {
					started <- struct{}{}
					<-ctx.Done()
					causes <- ctx.Err()
					return nil, ctx.Err()
				}, func(ctx vivid.ActorContext, r vivid.AsyncResult) { results <- r })
				require.NoError(t, err)
				handles <- h
			}))
			require.NoError(t, err)
			s.Tell(ref, 1)
			h := receiveRetryResult(t, handles)
			receiveRetryResult(t, started)
			if cancel {
				require.True(t, h.Cancel())
				require.ErrorIs(t, receiveRetryResult(t, causes), context.Canceled)
				require.ErrorIs(t, receiveRetryResult(t, results).Error, context.Canceled)
			} else {
				require.ErrorIs(t, receiveRetryResult(t, causes), context.DeadlineExceeded)
				require.ErrorIs(t, receiveRetryResult(t, results).Error, vivid.ErrorFutureTimeout)
			}
		})
	}
}
