package actor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	wire "github.com/kercylan98/vivid/internal/delivery"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func deliveryTestSystem(t *testing.T) *System {
	t.Helper()
	s := deliveryUnstarted(t, admissionSystemAddress(t))
	require.NoError(t, s.Start())
	t.Cleanup(func() { _ = s.Stop(3 * time.Second) })
	return s
}
func deliveryUnstarted(t *testing.T, address string, advertised ...string) *System {
	t.Helper()
	return NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))), vivid.WithActorSystemRemoting(address, advertised...), vivid.WithActorSystemRemotingOption(vivid.WithActorSystemRemotingReconnect(0, 10*time.Millisecond, 10*time.Millisecond, 1, false)), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("delivery-test", new(topicTestMessage)) })))
}
func deliveryNext(t *testing.T, c vivid.DeliveryConsumer) vivid.DeliveryEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	e, err := c.Next(ctx)
	require.NoError(t, err)
	return e
}
func deliveryWait(t *testing.T, r vivid.DeliveryReceipt) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	require.NoError(t, r.Wait(ctx))
}
func deliveryProducer(t *testing.T, s *System, address, name string, options ...vivid.DeliveryProducerOption) vivid.DeliveryProducer {
	t.Helper()
	options = append(options, vivid.WithDeliveryRetryInterval(10*time.Millisecond))
	p, err := s.Delivery().Producer(address, name, options...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	return p
}
func TestDelivery_LocalBackpressureOrderingAndOwnership(t *testing.T) {
	s := deliveryTestSystem(t)
	c, err := s.Delivery().Consumer("orders", vivid.WithDeliveryConsumerCapacity(1))
	require.NoError(t, err)
	p := deliveryProducer(t, s, "", "orders", vivid.WithDeliveryProducerCapacity(2))
	message := &topicTestMessage{Value: 1, Data: []byte{1, 2}}
	first, err := p.Enqueue(context.Background(), message)
	require.NoError(t, err)
	message.Value = 99
	message.Data[0] = 99
	second, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	_, err = p.Enqueue(context.Background(), &topicTestMessage{Value: 3})
	require.ErrorIs(t, err, vivid.ErrorDeliveryOverloaded)
	event := deliveryNext(t, c)
	require.Equal(t, 1, event.Message().(*topicTestMessage).Value)
	require.Equal(t, byte(1), event.Message().(*topicTestMessage).Data[0])
	require.Equal(t, first.ProducerID(), event.ProducerID())
	require.Equal(t, first.Sequence(), event.Sequence())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, first.Wait(ctx), vivid.ErrorDeliveryOutcomeUnknown)
	ctx, cancel = context.WithTimeout(context.Background(), 40*time.Millisecond)
	_, err = c.Next(ctx)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, event.Confirm())
	require.NoError(t, event.Confirm())
	deliveryWait(t, first)
	event = deliveryNext(t, c)
	require.Equal(t, 2, event.Message().(*topicTestMessage).Value)
	require.NoError(t, event.Confirm())
	deliveryWait(t, second)
	require.Eventually(t, func() bool { return p.Stats().Pending == 0 }, time.Second, time.Millisecond)
}
func TestDelivery_TCPReceiverCreditAndMultipleProducers(t *testing.T) {
	a, b := deliveryTestSystem(t), deliveryTestSystem(t)
	c, err := b.Delivery().Consumer("orders", vivid.WithDeliveryConsumerCapacity(1))
	require.NoError(t, err)
	p := deliveryProducer(t, a, b.Ref().GetAddress(), "orders")
	q := deliveryProducer(t, a, b.Ref().GetAddress(), "orders")
	first, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	e := deliveryNext(t, c)
	second, err := q.Enqueue(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return errors.Is(q.Stats().LastError, vivid.ErrorDeliveryOverloaded) }, 2*time.Second, time.Millisecond)
	b.deliveries.mu.Lock()
	require.Equal(t, 1, b.deliveries.pending)
	require.Equal(t, 1, c.(*deliveryConsumer).pending)
	b.deliveries.mu.Unlock()
	require.NoError(t, e.Confirm())
	deliveryWait(t, first)
	e = deliveryNext(t, c)
	require.Equal(t, 2, e.Message().(*topicTestMessage).Value)
	require.NoError(t, e.Confirm())
	deliveryWait(t, second)
}

type deliveryResponseGate struct {
	remoting.NetworkEnvelopHandler
	enabled atomic.Bool
	drops   atomic.Int64
	held    chan probeRequest
}

func (h *deliveryResponseGate) HandleRemotingEnvelop(system bool, sender, receiver string, message any) error {
	if r, ok := message.(*wire.Response); ok && r.Code == wire.Confirmed && h.enabled.Load() {
		h.drops.Add(1)
		select {
		case h.held <- probeRequest{system, sender, receiver, message}:
		default:
		}
		return nil
	}
	return h.NetworkEnvelopHandler.HandleRemotingEnvelop(system, sender, receiver, message)
}
func TestDelivery_TCPLostConfirmationNeverRedeliversWithinSession(t *testing.T) {
	a := deliveryUnstarted(t, admissionSystemAddress(t))
	gate := &deliveryResponseGate{NetworkEnvelopHandler: a.remotingEnvelopHandler, held: make(chan probeRequest, 8)}
	a.remotingEnvelopHandler = gate
	require.NoError(t, a.Start())
	t.Cleanup(func() { _ = a.Stop(3 * time.Second) })
	b := deliveryTestSystem(t)
	c, err := b.Delivery().Consumer("orders")
	require.NoError(t, err)
	p := deliveryProducer(t, a, b.Ref().GetAddress(), "orders")
	gate.enabled.Store(true)
	r, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 7})
	require.NoError(t, err)
	event := deliveryNext(t, c)
	require.NoError(t, event.Confirm())
	held := receiveRetryResult(t, gate.held)
	// 在首次确认被丢弃后，等同一序号的重传确认再次到达。
	receiveRetryResult(t, gate.held)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	require.ErrorIs(t, r.Wait(ctx), vivid.ErrorDeliveryOutcomeUnknown)
	cancel()
	require.Equal(t, 1, p.Stats().Pending)
	ctx, cancel = context.WithTimeout(context.Background(), 40*time.Millisecond)
	_, err = c.Next(ctx)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	gate.enabled.Store(false)
	require.NoError(t, gate.NetworkEnvelopHandler.HandleRemotingEnvelop(held.system, held.sender, held.receiver, held.message))
	deliveryWait(t, r)
	require.Positive(t, gate.drops.Load())
	r, err = p.Enqueue(context.Background(), &topicTestMessage{Value: 8})
	require.NoError(t, err)
	event = deliveryNext(t, c)
	require.Equal(t, uint64(2), event.Sequence())
	require.NoError(t, event.Confirm())
	deliveryWait(t, r)
}
func TestDelivery_SessionReplacementAndExpiry(t *testing.T) {
	s := deliveryTestSystem(t)
	c, err := s.Delivery().Consumer("orders")
	require.NoError(t, err)
	p := deliveryProducer(t, s, "", "orders")
	r, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	old := deliveryNext(t, c)
	c.Close()
	require.ErrorIs(t, old.Confirm(), vivid.ErrorDeliveryStale)
	c, err = s.Delivery().Consumer("orders")
	require.NoError(t, err)
	fresh := deliveryNext(t, c)
	require.Equal(t, old.ProducerID(), fresh.ProducerID())
	require.Equal(t, old.Sequence(), fresh.Sequence())
	require.NoError(t, fresh.Confirm())
	deliveryWait(t, r)
	r, err = p.Enqueue(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	expired := deliveryNext(t, c)
	s.deliveries.mu.Lock()
	expired.(*deliveryEvent).session.expires = time.Now().Add(-time.Second)
	s.deliveries.nextSweep = time.Time{}
	s.deliveries.mu.Unlock()
	require.ErrorIs(t, expired.Confirm(), vivid.ErrorDeliveryStale)
	fresh = deliveryNext(t, c)
	require.Equal(t, expired.Sequence(), fresh.Sequence())
	require.NoError(t, fresh.Confirm())
	deliveryWait(t, r)
}
func TestDelivery_DurableProducerReopenKeepsIdentityAndOrder(t *testing.T) {
	a, b := deliveryTestSystem(t), deliveryTestSystem(t)
	c, err := b.Delivery().Consumer("orders")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "orders.outbox")
	p := deliveryProducer(t, a, b.Ref().GetAddress(), "orders", vivid.WithDeliveryOutbox(path))
	one, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	two, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	event := deliveryNext(t, c)
	require.NoError(t, p.Close())
	require.ErrorIs(t, one.Wait(context.Background()), vivid.ErrorDeliveryOutcomeUnknown)
	// 正常关闭未确认的生产者后，恢复继续原消费会话，不重复交付已经在消费者手中的事件。
	p = deliveryProducer(t, a, b.Ref().GetAddress(), "orders", vivid.WithDeliveryOutbox(path))
	require.NoError(t, event.Confirm())
	event = deliveryNext(t, c)
	require.Equal(t, two.ProducerID(), event.ProducerID())
	require.Equal(t, two.Sequence(), event.Sequence())
	require.NoError(t, event.Confirm())
	require.Eventually(t, func() bool { return p.Stats().Pending == 0 }, 3*time.Second, time.Millisecond)
	require.NoError(t, p.Close())
	p = deliveryProducer(t, a, b.Ref().GetAddress(), "orders", vivid.WithDeliveryOutbox(path))
	three, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 3})
	require.NoError(t, err)
	require.Equal(t, one.ProducerID(), three.ProducerID())
	require.Equal(t, uint64(3), three.Sequence())
	event = deliveryNext(t, c)
	require.NoError(t, event.Confirm())
	deliveryWait(t, three)
}
func TestDelivery_ActorAckGatingAndLifecycle(t *testing.T) {
	s := deliveryTestSystem(t)
	launch := make(chan *Context, 2)
	events := make(chan vivid.DeliveryEvent, 3)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch v := ctx.Message().(type) {
		case *vivid.OnLaunch:
			launch <- ctx.(*Context)
		case vivid.DeliveryEvent:
			events <- v
		}
	}), vivid.WithActorName("delivery-owner"))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	c, err := s.Delivery().ConsumerActor("orders", owner)
	require.NoError(t, err)
	p := deliveryProducer(t, s, "", "orders")
	q := deliveryProducer(t, s, "", "orders")
	one, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	first := receiveRetryResult(t, events)
	two, err := q.Enqueue(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	s.deliveries.mu.Lock()
	active := len(c.(*deliveryConsumer).sessions)
	s.deliveries.mu.Unlock()
	require.Positive(t, active)
	select {
	case <-events:
		t.Fatal("forwarded another event before confirmation")
	case <-time.After(40 * time.Millisecond):
	}
	require.NoError(t, first.Confirm())
	deliveryWait(t, one)
	require.NoError(t, receiveRetryResult(t, events).Confirm())
	deliveryWait(t, two)
	parsed, err := s.ParseRef(ref.String())
	require.NoError(t, err)
	_, err = s.Delivery().ConsumerActor("invalid", &eventStreamContext{ref: parsed, logger: s.Logger()})
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	s.Kill(ref, false)
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("actor consumer was not closed")
	}
	_, err = s.Delivery().ConsumerActor("orders", owner)
	require.ErrorIs(t, err, vivid.ErrorActorDeaded)
}
func TestDelivery_LimitsShutdownAndConcurrentClose(t *testing.T) {
	s := deliveryTestSystem(t)
	_, err := s.Delivery().Consumer("bad name")
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	c, err := s.Delivery().Consumer("orders", vivid.WithDeliveryConsumerCapacity(wire.MaxPending), vivid.WithDeliveryConsumerMaxBytes(wire.MaxBytes))
	require.NoError(t, err)
	_, err = s.Delivery().Consumer("other")
	require.ErrorIs(t, err, vivid.ErrorDeliveryOverloaded)
	c.Close()
	c, err = s.Delivery().Consumer("orders")
	require.NoError(t, err)
	p := deliveryProducer(t, s, "", "orders", vivid.WithDeliveryProducerMaxBytes(64))
	_, err = p.Enqueue(context.Background(), &topicTestMessage{Data: make([]byte, 128)})
	require.ErrorIs(t, err, vivid.ErrorDeliveryOverloaded)
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 20 {
				_, _ = p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
			}
		})
	}
	workers.Wait()
	require.NoError(t, p.Close())
	blocked := make(chan error, 1)
	go func() { _, err := c.Next(context.Background()); blocked <- err }()
	// Next 可能先读到已接纳事件，另开空消费者验证停止解阻。
	empty, err := s.Delivery().Consumer("empty")
	require.NoError(t, err)
	waiting := make(chan error, 1)
	go func() { _, err := empty.Next(context.Background()); waiting <- err }()
	require.NoError(t, s.Stop(3*time.Second))
	require.ErrorIs(t, receiveRetryResult(t, waiting), vivid.ErrorDeliveryClosed)
	receiveRetryResult(t, blocked)
	_, err = s.Delivery().Producer("", "orders")
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
}
func TestDelivery_TCPPartitionRecovery(t *testing.T) {
	network := &raftRuntimeNetwork{addresses: make(map[string]uint64), isolated: make(map[uint64]bool), links: make(map[*raftRuntimeLink]bool)}
	t.Cleanup(func() {
		network.mu.Lock()
		network.closed = true
		for _, l := range network.listeners {
			_ = l.Close()
		}
		for link := range network.links {
			link.close()
		}
		network.mu.Unlock()
		network.wg.Wait()
	})
	node := func(id uint64) *System {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		backend := admissionSystemAddress(t)
		network.mu.Lock()
		network.addresses[listener.Addr().String()] = id
		network.listeners = append(network.listeners, listener)
		network.mu.Unlock()
		network.wg.Add(1)
		go network.proxy(listener, backend, id)
		s := deliveryUnstarted(t, backend, listener.Addr().String())
		require.NoError(t, s.Start())
		t.Cleanup(func() { _ = s.Stop(3 * time.Second) })
		return s
	}
	a, b := node(1), node(2)
	c, err := b.Delivery().Consumer("orders")
	require.NoError(t, err)
	p := deliveryProducer(t, a, b.Ref().GetAddress(), "orders")
	one, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	e := deliveryNext(t, c)
	require.NoError(t, e.Confirm())
	deliveryWait(t, one)
	network.partition(2)
	two, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	require.ErrorIs(t, two.Wait(ctx), vivid.ErrorDeliveryOutcomeUnknown)
	cancel()
	network.partition()
	e = deliveryNext(t, c)
	require.Equal(t, uint64(2), e.Sequence())
	require.NoError(t, e.Confirm())
	deliveryWait(t, two)
	three, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 3})
	require.NoError(t, err)
	e = deliveryNext(t, c)
	require.Equal(t, 3, e.Message().(*topicTestMessage).Value)
	require.NoError(t, e.Confirm())
	deliveryWait(t, three)
}

func TestDelivery_SystemRestartAndActorRestartCleanup(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{false: "restart", true: "failed restart"}[fails], func(t *testing.T) {
			s := deliveryTestSystem(t)
			launches := make(chan *Context, 2)
			behavior := vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(*vivid.OnLaunch); ok {
					launches <- ctx.(*Context)
				}
			})
			ref, err := s.ActorOf(behavior, vivid.WithActorProvider(vivid.ActorProviderFN(func() vivid.Actor {
				if fails {
					return nil
				}
				return behavior
			})))
			require.NoError(t, err)
			owner := receiveRetryResult(t, launches)
			c, err := s.Delivery().ConsumerActor("orders", owner)
			require.NoError(t, err)
			s.AdvancedTell(true, ref, &RestartMessage{Reason: "delivery lifecycle"})
			if fails {
				select {
				case <-c.Done():
				case <-time.After(time.Second):
					t.Fatal("failed restart retained consumer")
				}
			} else {
				receiveRetryResult(t, launches)
				select {
				case <-c.Done():
					t.Fatal("successful restart closed consumer")
				default:
				}
				s.Kill(ref, false)
				select {
				case <-c.Done():
				case <-time.After(time.Second):
					t.Fatal("kill retained consumer")
				}
			}
		})
	}
	a, b := deliveryTestSystem(t), deliveryTestSystem(t)
	c, err := b.Delivery().Consumer("orders")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "system-restart.outbox")
	p := deliveryProducer(t, a, b.Ref().GetAddress(), "orders", vivid.WithDeliveryOutbox(path))
	r, err := p.Enqueue(context.Background(), &topicTestMessage{Value: 9})
	require.NoError(t, err)
	event := deliveryNext(t, c)
	require.NoError(t, a.Stop(3*time.Second))
	require.ErrorIs(t, r.Wait(context.Background()), vivid.ErrorDeliveryOutcomeUnknown)
	fresh := deliveryTestSystem(t)
	p = deliveryProducer(t, fresh, b.Ref().GetAddress(), "orders", vivid.WithDeliveryOutbox(path))
	require.NoError(t, event.Confirm())
	require.Eventually(t, func() bool { return p.Stats().Confirmed == 1 && p.Stats().Pending == 0 }, 3*time.Second, time.Millisecond)
}
func TestDelivery_StreamSinkWaitsForBusinessConfirmation(t *testing.T) {
	a, b := deliveryTestSystem(t), deliveryTestSystem(t)
	c, err := b.Delivery().Consumer("orders")
	require.NoError(t, err)
	p := deliveryProducer(t, a, b.Ref().GetAddress(), "orders")
	done := make(chan error, 1)
	go func() {
		done <- vivid.StreamFromSlice([]*topicTestMessage{{Value: 1}, {Value: 2}}).ToDelivery(context.Background(), p)
	}()
	first := deliveryNext(t, c)
	require.Equal(t, 1, first.Message().(*topicTestMessage).Value)
	select {
	case <-done:
		t.Fatal("stream advanced before confirmation")
	default:
	}
	require.NoError(t, first.Confirm())
	second := deliveryNext(t, c)
	require.Equal(t, 2, second.Message().(*topicTestMessage).Value)
	require.NoError(t, second.Confirm())
	require.NoError(t, receiveRetryResult(t, done))
}
func TestDelivery_InitializationRollback(t *testing.T) {
	s := deliveryTestSystem(t)
	_, err := s.ActorOf(vivid.NewPrelaunchActor(func(ctx vivid.PrelaunchContext) error {
		_, err := s.Delivery().ConsumerActor("rollback", ctx)
		require.NoError(t, err)
		return errors.New("rollback")
	}, vivid.ActorFN(func(vivid.ActorContext) {})))
	require.Error(t, err)
	c, err := s.Delivery().Consumer("rollback")
	require.NoError(t, err)
	c.Close()
}

func TestDelivery_DecodePanicClosesConsumer(t *testing.T) {
	s := NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("panic", new(panicTopicMessage)) })))
	require.NoError(t, s.Start())
	t.Cleanup(func() { _ = s.Stop(3 * time.Second) })
	c, err := s.Delivery().Consumer("orders")
	require.NoError(t, err)
	p := deliveryProducer(t, s, "", "orders")
	r, err := p.Enqueue(context.Background(), &panicTopicMessage{})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = c.Next(ctx)
	require.ErrorContains(t, err, "decoder panic")
	select {
	case <-c.Done():
	default:
		t.Fatal("bad decoder retained consumer")
	}
	s.deliveries.mu.Lock()
	require.Zero(t, s.deliveries.pending)
	require.Zero(t, s.deliveries.loaded)
	s.deliveries.mu.Unlock()
	require.NoError(t, p.Close())
	require.ErrorIs(t, r.Wait(context.Background()), vivid.ErrorDeliveryOutcomeUnknown)
}
func TestDelivery_ReceiverByteAndSessionLimits(t *testing.T) {
	s := deliveryTestSystem(t)
	c, err := s.Delivery().Consumer("orders", vivid.WithDeliveryConsumerMaxBytes(32))
	require.NoError(t, err)
	b := s.deliveries
	open := b.accept(&wire.Request{Op: wire.Open, Consumer: "orders", Producer: "p", Sequence: 1})
	require.Equal(t, wire.Ready, open.Code)
	require.Equal(t, uint32(32), open.Credit)
	push := &wire.Request{Op: wire.Push, Consumer: "orders", Producer: "p", Session: open.Session, Sequence: 1, Data: make([]byte, 33)}
	require.Equal(t, wire.Busy, b.accept(push).Code)
	push.Data = push.Data[:32]
	require.Equal(t, wire.Pending, b.accept(push).Code)
	require.Equal(t, wire.Pending, b.accept(push).Code)
	b.mu.Lock()
	require.Equal(t, 1, b.pending)
	require.Len(t, c.(*deliveryConsumer).queue, 1)
	e := c.(*deliveryConsumer).queue[0]
	b.mu.Unlock()
	require.NoError(t, e.Confirm())
	require.Equal(t, wire.Confirmed, b.accept(push).Code)
	for i := 1; i < wire.MaxSessions; i++ {
		response := b.accept(&wire.Request{Op: wire.Open, Consumer: "orders", Producer: fmt.Sprintf("p%d", i), Sequence: 1})
		require.Equal(t, wire.Ready, response.Code)
	}
	request := &wire.Request{Op: wire.Open, Consumer: "orders", Producer: "overflow", Sequence: 1}
	require.Equal(t, wire.Busy, b.accept(request).Code)
	b.mu.Lock()
	b.sessions[open.Session].expires = time.Now().Add(-time.Second)
	b.nextSweep = time.Time{}
	b.mu.Unlock()
	require.Equal(t, wire.Ready, b.accept(request).Code)
	c.Close()
	b.mu.Lock()
	require.Empty(t, b.sessions)
	require.Zero(t, b.pending)
	b.mu.Unlock()
}

func BenchmarkDelivery_ConfirmLoopback(b *testing.B) {
	s := NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("delivery-test", new(topicTestMessage)) })))
	require.NoError(b, s.Start())
	defer s.Stop(3 * time.Second)
	c, err := s.Delivery().Consumer("orders")
	require.NoError(b, err)
	defer c.Close()
	p, err := s.Delivery().Producer("", "orders")
	require.NoError(b, err)
	defer p.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := make(chan struct{})
	defer func() { cancel(); <-worker }()
	go func() {
		defer close(worker)
		for {
			event, err := c.Next(ctx)
			if err != nil {
				return
			}
			if err = event.Confirm(); err != nil {
				return
			}
		}
	}()
	message := &topicTestMessage{Value: 1}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := p.Send(ctx, message); err != nil {
			b.Fatal(err)
		}
	}
}
