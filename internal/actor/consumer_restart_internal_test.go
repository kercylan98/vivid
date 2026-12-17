package actor

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestConsumer_ForwardDuringRestart(t *testing.T) {
	for _, kind := range []string{"topic", "delivery"} {
		for _, fails := range []bool{false, true} {
			name := "restart"
			if fails {
				name = "failed restart"
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				s := topicTestSystem(t, "consumer-restart")
				entered, resume := make(chan struct{}), make(chan struct{})
				var once sync.Once
				release := func() { once.Do(func() { close(resume) }) }
				defer release()
				launches := make(chan *Context, 2)
				events := make(chan vivid.Message, 1)
				behavior := vivid.NewPreRestartActor(func(vivid.RestartContext) error {
					close(entered)
					<-resume
					return nil
				}, vivid.ActorFN(func(ctx vivid.ActorContext) {
					switch event := ctx.Message().(type) {
					case *vivid.OnLaunch:
						launches <- ctx.(*Context)
					case vivid.TopicEvent:
						events <- event.Message()
						event.Ack()
					case vivid.DeliveryEvent:
						events <- event.Message()
						_ = event.Confirm()
					}
				}))
				ref, err := s.ActorOf(behavior, vivid.WithActorMailboxCapacity(1), vivid.WithActorProvider(vivid.ActorProviderFN(func() vivid.Actor {
					if fails {
						return nil
					}
					return behavior
				})))
				require.NoError(t, err)
				owner := receiveRetryResult(t, launches)
				var done <-chan struct{}
				var publish func()
				if kind == "topic" {
					topic := s.Cluster().Topic("orders")
					sub, err := topic.SubscribeActor(owner, vivid.WithTopicSubscriptionCapacity(1))
					require.NoError(t, err)
					done = sub.Done()
					publish = func() {
						_, err := topic.Publish(context.Background(), &topicTestMessage{Value: 1})
						require.NoError(t, err)
						// 等待事件被转发任务取出，确保流量实际遇到重启窗口。
						require.Eventually(t, func() bool { return len(sub.(*topicSubscription).queue) == 0 }, time.Second, time.Millisecond)
					}
				} else {
					c, err := s.Delivery().ConsumerActor("orders", owner, vivid.WithDeliveryConsumerCapacity(1))
					require.NoError(t, err)
					done = c.Done()
					p := deliveryProducer(t, s, "", "orders")
					publish = func() {
						_, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
						require.NoError(t, err)
						require.Eventually(t, func() bool { return p.Stats().LastError != nil }, time.Second, time.Millisecond)
					}
				}
				s.AdvancedTell(true, ref, &RestartMessage{Reason: "consumer forwarding"})
				receiveRetryResult(t, entered)
				publish()
				release()
				if fails {
					receiveRetryResult(t, done)
					return
				}
				receiveRetryResult(t, launches)
				require.Equal(t, 1, receiveRetryResult(t, events).(*topicTestMessage).Value)
				select {
				case <-done:
					t.Fatal("successful restart closed consumer")
				default:
				}
			})
		}
	}
}

func TestDelivery_ActorRestartRedeliversUnconfirmed(t *testing.T) {
	s := deliveryTestSystem(t)
	launches := make(chan *Context, 2)
	events := make(chan vivid.DeliveryEvent, 3)
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	behavior := vivid.NewPreRestartActor(func(vivid.RestartContext) error {
		close(entered)
		<-resume
		return nil
	}, vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch event := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launches <- ctx.(*Context)
		case vivid.DeliveryEvent:
			events <- event
		}
	}))
	ref, err := s.ActorOf(behavior, vivid.WithActorProvider(vivid.ActorProviderFN(func() vivid.Actor { return behavior })))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launches)
	c, err := s.Delivery().ConsumerActor("orders", owner, vivid.WithDeliveryConsumerCapacity(1))
	require.NoError(t, err)
	p := deliveryProducer(t, s, "", "orders")
	first, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1, Data: []byte{1}})
	require.NoError(t, err)
	old := receiveRetryResult(t, events)
	old.Message().(*topicTestMessage).Data[0] = 99
	second, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "unconfirmed delivery"})
	receiveRetryResult(t, entered)
	require.ErrorIs(t, old.Confirm(), vivid.ErrorDeliveryStale)
	// 模拟已取得旧事件的转发恰好晚于重启入队，旧事件不能进入新业务实例。
	s.Tell(ref, old)
	release()
	receiveRetryResult(t, launches)
	fresh := receiveRetryResult(t, events)
	require.NotSame(t, old, fresh)
	require.Equal(t, first.ProducerID(), fresh.ProducerID())
	require.Equal(t, first.Sequence(), fresh.Sequence())
	require.Equal(t, []byte{1}, fresh.Message().(*topicTestMessage).Data)
	require.NoError(t, fresh.Confirm())
	deliveryWait(t, first)
	fresh = receiveRetryResult(t, events)
	require.Equal(t, second.Sequence(), fresh.Sequence())
	require.Equal(t, 2, fresh.Message().(*topicTestMessage).Value)
	require.NoError(t, fresh.Confirm())
	deliveryWait(t, second)
	require.Eventually(t, func() bool {
		s.deliveries.mu.Lock()
		defer s.deliveries.mu.Unlock()
		return c.(*deliveryConsumer).pending == 0 && s.deliveries.pending == 0 && s.deliveries.loaded == 0
	}, time.Second, time.Millisecond)
}

func TestTopic_ActorRestartReleasesUnacknowledged(t *testing.T) {
	s := topicTestSystem(t, "topic-unacknowledged-restart")
	launches := make(chan *Context, 2)
	events := make(chan vivid.TopicEvent, 3)
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	behavior := vivid.NewPreRestartActor(func(vivid.RestartContext) error {
		close(entered)
		<-resume
		return nil
	}, vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch event := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launches <- ctx.(*Context)
		case vivid.TopicEvent:
			events <- event
		}
	}))
	ref, err := s.ActorOf(behavior)
	require.NoError(t, err)
	owner := receiveRetryResult(t, launches)
	topic := s.Cluster().Topic("orders")
	sub, err := topic.SubscribeActor(owner, vivid.WithTopicSubscriptionCapacity(1))
	require.NoError(t, err)
	_, err = topic.Publish(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	old := receiveRetryResult(t, events)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "unacknowledged topic"})
	receiveRetryResult(t, entered)
	s.Tell(ref, old)
	_, err = topic.Publish(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err, "旧事件不能永久占用订阅容量")
	// 旧 Ack 不能释放重启期间接纳的新事件。
	old.Ack()
	_, err = topic.Publish(context.Background(), &topicTestMessage{Value: 3})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	release()
	receiveRetryResult(t, launches)
	fresh := receiveRetryResult(t, events)
	require.Equal(t, 2, fresh.Message().(*topicTestMessage).Value)
	fresh.Ack()
	_, err = topic.Publish(context.Background(), &topicTestMessage{Value: 3})
	require.NoError(t, err)
	fresh = receiveRetryResult(t, events)
	require.Equal(t, 3, fresh.Message().(*topicTestMessage).Value)
	fresh.Ack()
	select {
	case <-sub.Done():
		t.Fatal("successful restart closed subscription")
	default:
	}
}

func TestDelivery_StreamClosePreservesPending(t *testing.T) {
	s := deliveryTestSystem(t)
	c, err := s.Delivery().Consumer("orders")
	require.NoError(t, err)
	p := deliveryProducer(t, s, "", "orders")
	flow := vivid.StreamFromSlice([]*topicTestMessage{{Value: 1}, {Value: 2}})
	done := make(chan error, 1)
	go func() { done <- flow.ToDelivery(context.Background(), p) }()
	first := deliveryNext(t, c)
	flow.Close()
	err = receiveRetryResult(t, done)
	require.ErrorIs(t, err, vivid.ErrorDeliveryOutcomeUnknown)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, p.Stats().Pending, "关闭管线不能移除生产者已接纳的消息")
	require.NoError(t, first.Confirm())
	require.Eventually(t, func() bool { return p.Stats().Pending == 0 && p.Stats().Confirmed == 1 }, time.Second, time.Millisecond)
}

func TestDelivery_ConsumerRegisteredDuringRestart(t *testing.T) {
	s := deliveryTestSystem(t)
	launches := make(chan *Context, 2)
	registered := make(chan vivid.DeliveryConsumer, 1)
	events := make(chan vivid.DeliveryEvent, 1)
	resume := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	behavior := vivid.NewRestartedActor(func(ctx vivid.RestartContext) error {
		c, err := s.Delivery().ConsumerActor("orders", ctx)
		if err != nil {
			return err
		}
		registered <- c
		<-resume
		return nil
	}, vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch event := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launches <- ctx.(*Context)
		case vivid.DeliveryEvent:
			events <- event
		}
	}))
	ref, err := s.ActorOf(behavior)
	require.NoError(t, err)
	receiveRetryResult(t, launches)
	s.AdvancedTell(true, ref, &RestartMessage{Reason: "register during restart"})
	c := receiveRetryResult(t, registered)
	p := deliveryProducer(t, s, "", "orders")
	r, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return p.Stats().LastError != nil }, time.Second, time.Millisecond)
	s.deliveries.mu.Lock()
	pending := c.(*deliveryConsumer).pending
	s.deliveries.mu.Unlock()
	require.ErrorIs(t, p.Stats().LastError, vivid.ErrorDeliveryOverloaded)
	require.Zero(t, pending, "重启初始化中新建的消费者也不能提前接纳")
	release()
	receiveRetryResult(t, launches)
	require.NoError(t, receiveRetryResult(t, events).Confirm())
	deliveryWait(t, r)
}
