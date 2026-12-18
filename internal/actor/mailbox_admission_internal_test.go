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
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/stretchr/testify/require"
)

func TestMailboxAdmission_LocalAskTryTellAndSystemStop(t *testing.T) {
	s := deliveryTestSystem(t)
	launch := make(chan *Context, 1)
	processed := make(chan int, 4)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch v := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launch <- ctx.(*Context)
		case int:
			processed <- v
			ctx.Reply(v)
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	owner.mailbox.Pause()
	require.NoError(t, s.TryTell(ref, 1))
	require.ErrorIs(t, s.TryTell(ref, 2), vivid.ErrorMailboxOverloaded)
	require.ErrorIs(t, s.Ask(ref, 3).Wait(), vivid.ErrorMailboxOverloaded)
	owner.mailbox.Resume()
	require.Equal(t, 1, receiveRetryResult(t, processed))
	require.Eventually(t, func() bool {
		err := s.Ask(ref, 4).Wait()
		if errors.Is(err, vivid.ErrorMailboxOverloaded) {
			return false
		}
		return err == nil
	}, time.Second, time.Millisecond)
	require.Equal(t, 4, receiveRetryResult(t, processed))
	// Stop 通过系统消息关闭，暂停和满普通队列不能卡住生命周期。
	owner.mailbox.Pause()
	require.NoError(t, s.TryTell(ref, 5))
	require.NoError(t, s.Stop(3*time.Second))
	require.ErrorIs(t, s.TryTell(ref, 6), vivid.ErrorActorSystemStopped)
}
func TestMailboxAdmission_TCPAskRejectsImmediately(t *testing.T) {
	a, b := deliveryTestSystem(t), deliveryTestSystem(t)
	launch := make(chan *Context, 1)
	ref, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(*vivid.OnLaunch); ok {
			launch <- ctx.(*Context)
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	owner.mailbox.Pause()
	b.Tell(ref, &topicTestMessage{Value: 1})
	require.ErrorIs(t, a.Ask(ref, &topicTestMessage{Value: 2}, time.Second).Wait(), vivid.ErrorMailboxOverloaded)
	require.ErrorIs(t, a.TryTell(ref, &topicTestMessage{}), vivid.ErrorIllegalArgument)
	owner.mailbox.Resume()
}
func TestMailboxAdmission_ConsumerWaitsForBoundedActor(t *testing.T) {
	s := deliveryTestSystem(t)
	launch := make(chan *Context, 1)
	done := make(chan struct{}, 1)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch v := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launch <- ctx.(*Context)
		case vivid.DeliveryEvent:
			_ = v.Confirm()
			done <- struct{}{}
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	c, err := s.Delivery().ConsumerActor("orders", owner)
	require.NoError(t, err)
	defer c.Close()
	owner.mailbox.Pause()
	require.NoError(t, s.TryTell(ref, struct{}{}))
	p := deliveryProducer(t, s, "", "orders")
	r, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	require.ErrorIs(t, r.Wait(ctx), vivid.ErrorDeliveryOutcomeUnknown)
	cancel()
	owner.mailbox.Resume()
	receiveRetryResult(t, done)
	deliveryWait(t, r)
}
func TestMailboxAdmission_VirtualLocalAndRoutedBackpressure(t *testing.T) {
	for _, routed := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "routed"}[routed], func(t *testing.T) {
			var s *System
			var backend *routingTestBackend
			if routed {
				s, backend = newControlledRouteSystem(t, 16, func(context.Context, clusterstore.VirtualOwnership) error { return nil })
			} else {
				s = NewSystem()
				require.NoError(t, s.Start())
				t.Cleanup(func() { _ = s.Stop(3 * time.Second) })
			}
			s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", virtualActorTestFactory(func(string, string) vivid.Actor {
				return vivid.NewFixedOptionActor(vivid.ActorFN(virtualReply), vivid.WithActorMailboxCapacity(1))
			}))}
			ref := s.Cluster().VirtualRef("worker", "one")
			require.NoError(t, s.Ask(ref, 1).Wait())
			m := waitVirtualMailbox(t, s, "one")
			m.Pause()
			if routed {
				routeResult(t, routeAsk(s, backend, "one"), virtual.DeliveryAccepted)
				routeResult(t, routeAsk(s, backend, "one"), virtual.DeliveryOverloaded)
			} else {
				s.Tell(ref, 1)
				require.ErrorIs(t, s.Ask(ref, 2).Wait(), vivid.ErrorMailboxOverloaded)
			}
			m.coordinator.mu.Lock()
			require.Equal(t, 1, m.pending)
			m.coordinator.mu.Unlock()
			m.Resume()
			require.Eventually(t, func() bool { m.coordinator.mu.Lock(); defer m.coordinator.mu.Unlock(); return m.pending == 0 }, time.Second, time.Millisecond)
		})
	}
}
func TestMailboxAdmission_InvalidAndUnsupportedCustom(t *testing.T) {
	s := deliveryTestSystem(t)
	_, err := s.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}), vivid.WithActorMailboxCapacity(-1))
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	_, err = s.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}), vivid.WithActorMailboxCapacity(32769))
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	ref, err := s.ActorOf(vivid.ActorFN(func(vivid.ActorContext) {}))
	require.NoError(t, err)
	remote, err := s.CreateRef("127.0.0.1:1", "/test")
	require.NoError(t, err)
	require.ErrorIs(t, s.TryTell(remote, 1), vivid.ErrorIllegalArgument)
	require.ErrorIs(t, s.TryTell(nil, 1), vivid.ErrorIllegalArgument)
	missing, _ := s.CreateRef(s.Ref().GetAddress(), "/missing")
	require.ErrorIs(t, s.TryTell(missing, 1), vivid.ErrorActorDeaded)
	s.Kill(ref, false)
	require.Eventually(t, func() bool {
		value, ok := s.actorContexts.Load(ref.GetPath())
		return !ok || atomic.LoadInt32(&value.(*Context).state) != running
	}, time.Second, time.Millisecond)
	require.ErrorIs(t, s.TryTell(ref, 1), vivid.ErrorActorDeaded)
}

type customAdmissionActor struct{ vivid.Actor }
type customAdmissionMailbox struct{ vivid.Mailbox }

func (a *customAdmissionActor) FixedOptions(ctx vivid.FixedOptionContext) []vivid.ActorOption {
	return []vivid.ActorOption{vivid.WithActorMailbox(&customAdmissionMailbox{mailbox.NewUnboundedMailbox(4, ctx.(vivid.EnvelopHandler))})}
}
func TestMailboxAdmission_CustomMailboxKeepsAskAndLifecycle(t *testing.T) {
	s := deliveryTestSystem(t)
	a := &customAdmissionActor{vivid.ActorFN(func(ctx vivid.ActorContext) {
		if ctx.Message() == "ping" {
			ctx.Reply("pong")
		}
	})}
	ref, err := s.ActorOf(a)
	require.NoError(t, err)
	value, err := s.Ask(ref, "ping").Result()
	require.NoError(t, err)
	require.Equal(t, "pong", value)
	require.ErrorIs(t, s.TryTell(ref, "ping"), vivid.ErrorMailboxAdmissionUnsupported)
	require.NoError(t, s.Stop(3*time.Second))
	unstarted := NewSystem()
	require.ErrorIs(t, unstarted.TryTell(ref, 1), vivid.ErrorActorSystemNotStarted)
}
func TestMailboxAdmission_TopicWaitsForBoundedActor(t *testing.T) {
	s := topicTestSystem(t, "bounded-topics")
	launch := make(chan *Context, 1)
	events := make(chan vivid.TopicEvent, 1)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch v := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launch <- ctx.(*Context)
		case vivid.TopicEvent:
			events <- v
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	c, err := s.Cluster().Topic("orders").SubscribeActor(owner)
	require.NoError(t, err)
	defer c.Close()
	owner.mailbox.Pause()
	require.NoError(t, s.TryTell(ref, struct{}{}))
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	select {
	case <-events:
		t.Fatal("paused bounded actor processed topic event")
	case <-time.After(20 * time.Millisecond):
	}
	owner.mailbox.Resume()
	receiveRetryResult(t, events).Ack()
}

func TestMailboxAdmission_CustomConsumerForwarding(t *testing.T) {
	s := topicTestSystem(t, "custom-consumers")
	launch := make(chan *Context, 1)
	events := make(chan string, 2)
	actor := &customAdmissionActor{vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch v := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launch <- ctx.(*Context)
		case vivid.DeliveryEvent:
			_ = v.Confirm()
			events <- "delivery"
		case vivid.TopicEvent:
			v.Ack()
			events <- "topic"
		}
	})}
	_, err := s.ActorOf(actor)
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	c, err := s.Delivery().ConsumerActor("orders", owner)
	require.NoError(t, err)
	defer c.Close()
	sub, err := s.Cluster().Topic("orders").SubscribeActor(owner)
	require.NoError(t, err)
	defer sub.Close()
	p := deliveryProducer(t, s, "", "orders")
	r, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	seen := []string{receiveRetryResult(t, events), receiveRetryResult(t, events)}
	require.ElementsMatch(t, []string{"topic", "delivery"}, seen)
	deliveryWait(t, r)
}
func TestMailboxAdmission_PrelaunchConsumerWaitsForRegistration(t *testing.T) {
	s := topicTestSystem(t, "prelaunch-consumers")
	created := make(chan struct{}, 1)
	release := make(chan struct{})
	events := make(chan string, 2)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var consumer vivid.DeliveryConsumer
	var subscription vivid.TopicSubscription
	initialized := make(chan error, 1)
	go func() {
		_, err := s.ActorOf(vivid.NewPrelaunchActor(func(ctx vivid.PrelaunchContext) error {
			var err error
			consumer, err = s.Delivery().ConsumerActor("orders", ctx)
			if err != nil {
				return err
			}
			subscription, err = s.Cluster().Topic("orders").SubscribeActor(ctx)
			if err != nil {
				return err
			}
			created <- struct{}{}
			<-release
			return nil
		}, vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch v := ctx.Message().(type) {
			case vivid.DeliveryEvent:
				_ = v.Confirm()
				events <- "delivery"
			case vivid.TopicEvent:
				v.Ack()
				events <- "topic"
			}
		})))
		initialized <- err
	}()
	receiveRetryResult(t, created)
	p := deliveryProducer(t, s, "", "orders")
	r, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	select {
	case <-consumer.Done():
		t.Fatal("prelaunch consumer was closed before registration")
	case <-subscription.Done():
		t.Fatal("prelaunch subscription was closed before registration")
	case <-time.After(30 * time.Millisecond):
	}
	unblock()
	require.NoError(t, receiveRetryResult(t, initialized))
	seen := []string{receiveRetryResult(t, events), receiveRetryResult(t, events)}
	require.ElementsMatch(t, []string{"topic", "delivery"}, seen)
	deliveryWait(t, r)
}
func TestMailboxAdmission_PlainTellDoesNotInjectFutureErrors(t *testing.T) {
	s := deliveryTestSystem(t)
	launch := make(chan *Context, 1)
	errorsReceived := make(chan error, 1)
	receiver, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(*vivid.OnLaunch); ok {
			launch <- ctx.(*Context)
		}
	}), vivid.WithActorMailboxCapacity(1))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	owner.mailbox.Pause()
	s.Tell(receiver, 1)
	sent := make(chan struct{}, 1)
	_, err = s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch v := ctx.Message().(type) {
		case *vivid.OnLaunch:
			ctx.Tell(receiver, 2)
			sent <- struct{}{}
		case error:
			errorsReceived <- v
		}
	}), vivid.WithActorName("@future@worker"))
	require.NoError(t, err)
	receiveRetryResult(t, sent)
	select {
	case err := <-errorsReceived:
		t.Fatalf("plain sender received injected error: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	owner.mailbox.Resume()
}
