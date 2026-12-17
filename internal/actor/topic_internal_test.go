package actor

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/remoting"
	wire "github.com/kercylan98/vivid/internal/topic"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

type topicTestMessage struct {
	Value int
	Data  []byte
}

func (*topicTestMessage) Encode(w *vivid.Writer, m any) error {
	p := m.(*topicTestMessage)
	return w.Write(p.Value, p.Data).Err()
}
func (*topicTestMessage) Decode(r *vivid.Reader, m any) error {
	p := m.(*topicTestMessage)
	return r.Read(&p.Value, &p.Data)
}
func topicTestSystem(t *testing.T, name string, seeds ...string) *System {
	t.Helper()
	s := NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))),
		vivid.WithActorSystemRemoting(admissionSystemAddress(t)),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName(name), vivid.WithActorSystemClusterSeeds(seeds...), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(10*time.Millisecond), vivid.WithActorSystemClusterGracefulShutdownTimeout(100*time.Millisecond)),
		vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("topic-test", new(topicTestMessage)) })))
	require.NoError(t, s.Start())
	t.Cleanup(func() {
		err := s.Stop(3 * time.Second)
		if !errors.Is(err, vivid.ErrorActorSystemAlreadyStopped) {
			require.NoError(t, err)
		}
	})
	require.NoError(t, s.clusterReady(2*time.Second).Wait())
	return s
}
func topicTestNext(t *testing.T, sub vivid.TopicSubscription) vivid.TopicEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	event, err := sub.Next(ctx)
	require.NoError(t, err)
	return event
}
func topicTestView(t *testing.T, s *System, count int) {
	t.Helper()
	require.Eventually(t, func() bool {
		snapshot, err := s.clusterSnapshot(time.Second).Result()
		if err != nil {
			return false
		}
		active := 0
		for _, m := range snapshot.Members() {
			if m.Status == vivid.ClusterMemberStatusUp {
				active++
			}
		}
		return active == count
	}, 3*time.Second, 10*time.Millisecond)
}
func TestTopic_LocalAtomicAdmissionAndOwnership(t *testing.T) {
	s := topicTestSystem(t, "topics-local")
	topic := s.Cluster().Topic("orders")
	fast, err := topic.Subscribe(vivid.WithTopicSubscriptionCapacity(2))
	require.NoError(t, err)
	defer fast.Close()
	slow, err := topic.Subscribe(vivid.WithTopicSubscriptionCapacity(1))
	require.NoError(t, err)
	defer slow.Close()
	input := &topicTestMessage{Value: 1, Data: []byte("immutable")}
	result, err := topic.Publish(context.Background(), input)
	require.NoError(t, err)
	require.Equal(t, 2, result.Nodes[0].Subscribers)
	input.Data[0] = 'X'
	first := topicTestNext(t, fast)
	second := topicTestNext(t, slow)
	require.Equal(t, "immutable", string(first.Message().(*topicTestMessage).Data))
	first.Message().(*topicTestMessage).Data[0] = 'Y'
	require.Equal(t, "immutable", string(second.Message().(*topicTestMessage).Data), "订阅者解码独立消息")
	first.Ack()
	result, err = topic.Publish(context.Background(), &topicTestMessage{Value: 2})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	require.Zero(t, result.Nodes[0].Subscribers)
	s.topics.mu.Lock()
	require.Len(t, fast.(*topicSubscription).pending, 0)
	require.Len(t, slow.(*topicSubscription).pending, 1)
	s.topics.mu.Unlock()
	second.Ack()
	second.Ack()
	_, err = topic.Publish(context.Background(), &topicTestMessage{Value: 3})
	require.NoError(t, err)
	require.Equal(t, 3, topicTestNext(t, fast).Message().(*topicTestMessage).Value)
	require.Equal(t, 3, topicTestNext(t, slow).Message().(*topicTestMessage).Value)
	fast.Close()
	slow.Close()
	s.topics.mu.Lock()
	require.Zero(t, s.topics.pending)
	require.Zero(t, s.topics.bytes)
	s.topics.mu.Unlock()
	_, err = fast.Next(context.Background())
	require.ErrorIs(t, err, vivid.ErrorTopicClosed)
}
func TestTopic_ByteAndGlobalCapacity(t *testing.T) {
	s := topicTestSystem(t, "topics-bytes")
	topic := s.Cluster().Topic("orders")
	sub, err := topic.Subscribe(vivid.WithTopicSubscriptionMaxBytes(100))
	require.NoError(t, err)
	_, err = topic.Publish(context.Background(), &topicTestMessage{Data: make([]byte, 100)})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	sub.Close()
	sub, err = topic.Subscribe()
	require.NoError(t, err)
	defer sub.Close()
	s.topics.mu.Lock()
	s.topics.bytes = topicBytesLimit
	s.topics.mu.Unlock()
	_, err = topic.Publish(context.Background(), &topicTestMessage{})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	s.topics.mu.Lock()
	s.topics.bytes = 0
	s.topics.pending = topicPendingLimit
	s.topics.mu.Unlock()
	_, err = topic.Publish(context.Background(), &topicTestMessage{})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	s.topics.mu.Lock()
	s.topics.pending = 0
	s.topics.mu.Unlock()
	for range topicPublishLimit {
		s.topics.slots <- struct{}{}
	}
	_, err = topic.Publish(context.Background(), &topicTestMessage{})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	for range topicPublishLimit {
		<-s.topics.slots
	}
	_, err = topic.Publish(context.Background(), &topicTestMessage{Data: make([]byte, 1<<20)})
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
}
func TestTopic_TCPFanoutAndPartialFailure(t *testing.T) {
	a := topicTestSystem(t, "topics-tcp")
	b := topicTestSystem(t, "topics-tcp", a.Ref().GetAddress())
	c := topicTestSystem(t, "topics-tcp", a.Ref().GetAddress())
	topicTestView(t, a, 3)
	topicTestView(t, b, 3)
	topicTestView(t, c, 3)
	subA, err := a.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	defer subA.Close()
	subB, err := b.Cluster().Topic("orders").Subscribe(vivid.WithTopicSubscriptionCapacity(1))
	require.NoError(t, err)
	defer subB.Close()
	subC, err := c.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	defer subC.Close()
	for i := range 3 {
		result, err := a.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: i})
		if i == 0 {
			require.NoError(t, err)
			require.Len(t, result.Nodes, 3)
		} else {
			require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
		}
		first := topicTestNext(t, subA)
		require.Equal(t, i, first.Message().(*topicTestMessage).Value)
		first.Ack()
		third := topicTestNext(t, subC)
		require.Equal(t, i, third.Message().(*topicTestMessage).Value)
		third.Ack()
	}
	held := topicTestNext(t, subB)
	require.Zero(t, held.Message().(*topicTestMessage).Value)
	held.Ack()
	_, err = a.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 3})
	require.NoError(t, err)
	require.Equal(t, 3, topicTestNext(t, subB).Message().(*topicTestMessage).Value)
}

type topicResponseGate struct {
	remoting.NetworkEnvelopHandler
	enabled atomic.Bool
	held    chan probeRequest
	calls   atomic.Int64
}

func (h *topicResponseGate) HandleRemotingEnvelop(system bool, sender, receiver string, message any) error {
	if _, ok := message.(*wire.Result); ok && h.enabled.Load() {
		h.calls.Add(1)
		h.held <- probeRequest{system, sender, receiver, message}
		return nil
	}
	return h.NetworkEnvelopHandler.HandleRemotingEnvelop(system, sender, receiver, message)
}
func TestTopic_LostReplyCancellationAndStop(t *testing.T) {
	for _, stopSystem := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "stop"}[stopSystem], func(t *testing.T) {
			gate := &topicResponseGate{held: make(chan probeRequest, 4)}
			a := NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))), vivid.WithActorSystemRemoting(admissionSystemAddress(t)), vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("topics-unknown"), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(10*time.Millisecond), vivid.WithActorSystemClusterGracefulShutdownTimeout(100*time.Millisecond)), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("topic-test", new(topicTestMessage)) })))
			gate.NetworkEnvelopHandler = a.remotingEnvelopHandler
			a.remotingEnvelopHandler = gate
			require.NoError(t, a.Start())
			t.Cleanup(func() { _ = a.Stop(3 * time.Second) })
			b := topicTestSystem(t, "topics-unknown", a.Ref().GetAddress())
			topicTestView(t, a, 2)
			sub, err := b.Cluster().Topic("orders").Subscribe()
			require.NoError(t, err)
			defer sub.Close()
			gate.enabled.Store(true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := a.Cluster().Topic("orders").Publish(ctx, &topicTestMessage{Value: 7}); done <- err }()
			reply := receiveRetryResult(t, gate.held)
			event := topicTestNext(t, sub)
			require.Equal(t, 7, event.Message().(*topicTestMessage).Value)
			event.Ack()
			if stopSystem {
				require.NoError(t, a.Stop(3*time.Second))
			} else {
				cancel()
			}
			require.ErrorIs(t, receiveRetryResult(t, done), vivid.ErrorTopicOutcomeUnknown)
			require.Equal(t, int64(1), gate.calls.Load(), "未知结果不能重投")
			if !stopSystem {
				gate.enabled.Store(false)
				require.NoError(t, gate.NetworkEnvelopHandler.HandleRemotingEnvelop(reply.system, reply.sender, reply.receiver, reply.message))
				_, err = a.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 8})
				require.NoError(t, err)
				require.Equal(t, 8, topicTestNext(t, sub).Message().(*topicTestMessage).Value)
			}
		})
	}
}
func TestTopic_ProtocolIsolation(t *testing.T) {
	s := topicTestSystem(t, "topics-isolation")
	sub, err := s.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	defer sub.Close()
	data := vivid.NewWriter()
	require.NoError(t, s.codec.Encode(data, &topicTestMessage{Value: 1}))
	valid := wire.Publish{Cluster: "topics-isolation", Instance: s.topics.instance, Topic: "orders", Data: data.Bytes()}
	for _, tc := range []struct {
		name   string
		change func(*wire.Publish)
		status uint8
	}{
		{"name", func(p *wire.Publish) { p.Cluster = "other" }, wire.Invalid},
		{"old instance", func(p *wire.Publish) { p.Instance = "old" }, wire.Stale},
		{"invalid topic", func(p *wire.Publish) { p.Topic = "bad topic" }, wire.Invalid},
	} {
		t.Run(tc.name, func(t *testing.T) { p := valid; tc.change(&p); require.Equal(t, tc.status, s.topics.accept(&p).Status) })
	}
	s.topics.mu.Lock()
	require.Empty(t, sub.(*topicSubscription).pending)
	s.topics.mu.Unlock()
	require.NoError(t, s.Stop(3*time.Second))
	require.Equal(t, wire.Stopped, s.topics.accept(&valid).Status)
	select {
	case <-sub.Done():
	default:
		t.Fatal("stop must close subscriptions")
	}
}
func TestTopic_ActorAckAndLifecycle(t *testing.T) {
	s := topicTestSystem(t, "topics-actor")
	events := make(chan vivid.TopicEvent, 3)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if event, ok := ctx.Message().(vivid.TopicEvent); ok {
			events <- event
		}
	}))
	require.NoError(t, err)
	owner := &eventStreamContext{ref: ref, logger: s.Logger()}
	sub, err := s.Cluster().Topic("orders").SubscribeActor(owner, vivid.WithTopicSubscriptionCapacity(2))
	require.NoError(t, err)
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	first := receiveRetryResult(t, events)
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	// 消费第二条前须确认第一条。检查真实队列与待确认额度，而非依赖睡眠。
	s.topics.mu.Lock()
	require.Len(t, sub.(*topicSubscription).pending, 2)
	s.topics.mu.Unlock()
	select {
	case <-events:
		t.Fatal("unacked actor consumer advanced")
	default:
	}
	first.Ack()
	require.Equal(t, 2, receiveRetryResult(t, events).Message().(*topicTestMessage).Value)
	_, err = sub.Next(context.Background())
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	s.Kill(ref, false)
	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		t.Fatal("actor subscription leaked")
	}
	_, err = s.Cluster().Topic("orders").SubscribeActor(owner)
	require.ErrorIs(t, err, vivid.ErrorActorDeaded)
	parsed, err := s.ParseRef(ref.String())
	require.NoError(t, err)
	_, err = s.Cluster().Topic("orders").SubscribeActor(&eventStreamContext{ref: parsed, logger: s.Logger()})
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
}
func TestTopic_ConcurrentCloseAndPublish(t *testing.T) {
	s := topicTestSystem(t, "topics-concurrent")
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 20 {
				sub, err := s.Cluster().Topic("orders").Subscribe()
				if err != nil {
					return
				}
				_, _ = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{})
				sub.Close()
			}
		})
	}
	workers.Wait()
	s.topics.mu.Lock()
	require.Empty(t, s.topics.subscriptions)
	require.Zero(t, s.topics.pending)
	require.Zero(t, s.topics.bytes)
	s.topics.mu.Unlock()
}

func TestTopic_StreamSourceAndActorSink(t *testing.T) {
	a := topicTestSystem(t, "topics-stream")
	b := topicTestSystem(t, "topics-stream", a.Ref().GetAddress())
	topicTestView(t, a, 2)
	sub, err := b.Cluster().Topic("orders").Subscribe(vivid.WithTopicSubscriptionCapacity(1))
	require.NoError(t, err)
	sinkEntered := make(chan int, 2)
	sinkRelease := make(chan struct{})
	defer func() {
		select {
		case <-sinkRelease:
		default:
			close(sinkRelease)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	flow := vivid.StreamFromTopic[*topicTestMessage](sub).Take(2).Map(func(_ context.Context, p *topicTestMessage) (*topicTestMessage, error) { p.Value *= 10; return p, nil })
	// 使用 10 作为首条阻塞值，确保前一条在完整 Sink 回执前不释放订阅额度。
	ref, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(*topicTestMessage); ok {
			sinkEntered <- message.Value
			if message.Value == 10 {
				<-sinkRelease
			}
			ctx.Reply(true)
		}
	}))
	require.NoError(t, err)
	go func() { done <- flow.ToActor(ctx, b, ref) }()
	_, err = a.Cluster().Topic("orders").Publish(ctx, &topicTestMessage{Value: 1})
	require.NoError(t, err)
	require.Equal(t, 10, receiveRetryResult(t, sinkEntered))
	_, err = a.Cluster().Topic("orders").Publish(ctx, &topicTestMessage{Value: 2})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	close(sinkRelease)
	require.Eventually(t, func() bool { b.topics.mu.Lock(); defer b.topics.mu.Unlock(); return b.topics.pending == 0 }, time.Second, time.Millisecond)
	_, err = a.Cluster().Topic("orders").Publish(ctx, &topicTestMessage{Value: 2})
	require.NoError(t, err)
	require.Equal(t, 20, receiveRetryResult(t, sinkEntered))
	require.NoError(t, receiveRetryResult(t, done))
	select {
	case <-sub.Done():
	default:
		t.Fatal("stream completion must close subscription")
	}
}
func TestTopic_TCPProtocolBoundary(t *testing.T) {
	a := topicTestSystem(t, "topics-wire")
	b := topicTestSystem(t, "topics-wire", a.Ref().GetAddress())
	topicTestView(t, a, 2)
	sub, err := b.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	defer sub.Close()
	data := vivid.NewWriter()
	require.NoError(t, a.codec.Encode(data, &topicTestMessage{Value: 1}))
	target, err := a.CreateRef(b.Ref().GetAddress(), wire.Path)
	require.NoError(t, err)
	for _, tc := range []struct {
		cluster, instance string
		status            uint8
	}{
		{"other", b.topics.instance, wire.Invalid}, {"topics-wire", "previous-start", wire.Stale}, {"topics-wire", b.topics.instance, wire.Accepted},
	} {
		result, err := a.Ask(target, &wire.Publish{Cluster: tc.cluster, Instance: tc.instance, Topic: "orders", Data: data.Bytes()}, time.Second).Result()
		require.NoError(t, err)
		require.Equal(t, tc.status, result.(*wire.Result).Status)
	}
	require.Equal(t, 1, topicTestNext(t, sub).Message().(*topicTestMessage).Value)
}
func TestTopic_ValidationAndShutdown(t *testing.T) {
	s := NewSystem()
	_, err := s.Cluster().Topic("orders").Subscribe()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, s.Start())
	_, err = s.Cluster().Topic("orders").Subscribe()
	require.ErrorIs(t, err, vivid.ErrorClusterNotEnabled)
	require.NoError(t, s.Stop(time.Second))
	s = topicTestSystem(t, "topics-validation")
	for _, name := range []string{"", "bad topic", string([]byte{255})} {
		_, err = s.Cluster().Topic(name).Subscribe()
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	for _, option := range []vivid.TopicSubscriptionOption{vivid.WithTopicSubscriptionCapacity(0), vivid.WithTopicSubscriptionCapacity(topicPendingLimit + 1), vivid.WithTopicSubscriptionMaxBytes(0), vivid.WithTopicSubscriptionMaxBytes(topicBytesLimit + 1)} {
		_, err = s.Cluster().Topic("orders").Subscribe(option)
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	sub, err := s.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := sub.Next(context.Background()); done <- err }()
	require.NoError(t, s.Stop(3*time.Second))
	require.ErrorIs(t, receiveRetryResult(t, done), vivid.ErrorTopicClosed)
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{})
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
}

func TestTopic_ActorRestartRollbackAndReplacement(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{false: "restart", true: "failed restart"}[fails], func(t *testing.T) {
			s := topicTestSystem(t, "topics-lifetime")
			launches := make(chan *Context, 2)
			events := make(chan vivid.TopicEvent, 2)
			behavior := vivid.ActorFN(func(ctx vivid.ActorContext) {
				switch value := ctx.Message().(type) {
				case *vivid.OnLaunch:
					launches <- ctx.(*Context)
				case vivid.TopicEvent:
					events <- value
				}
			})
			provider := vivid.ActorProviderFN(func() vivid.Actor {
				if fails {
					return nil
				}
				return behavior
			})
			ref, err := s.ActorOf(behavior, vivid.WithActorName("owner"), vivid.WithActorProvider(provider))
			require.NoError(t, err)
			owner := receiveRetryResult(t, launches)
			sub, err := s.Cluster().Topic("orders").SubscribeActor(owner)
			require.NoError(t, err)
			s.AdvancedTell(true, ref, &RestartMessage{Reason: "topic lifetime"})
			if fails {
				require.Eventually(t, func() bool {
					select {
					case <-sub.Done():
						return true
					default:
						return false
					}
				}, time.Second, time.Millisecond)
				_, err = s.Cluster().Topic("orders").SubscribeActor(owner)
				require.ErrorIs(t, err, vivid.ErrorActorDeaded)
			} else {
				require.Same(t, owner, receiveRetryResult(t, launches))
				select {
				case <-sub.Done():
					t.Fatal("successful restart lost subscription")
				default:
				}
				_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 1})
				require.NoError(t, err)
				receiveRetryResult(t, events).Ack()
			}
			s.Kill(ref, false)
			require.Eventually(t, func() bool { _, exists := s.actorContexts.Load(ref.GetPath()); return !exists }, time.Second, time.Millisecond)
			fresh, err := s.ActorOf(behavior, vivid.WithActorName("owner"))
			require.NoError(t, err)
			freshOwner := receiveRetryResult(t, launches)
			freshSub, err := s.Cluster().Topic("orders").SubscribeActor(freshOwner)
			require.NoError(t, err)
			// 旧实例的重复清理及注册不可影响同名新实例。
			s.topics.closeOwner(ref.(*Ref).events)
			_, err = s.Cluster().Topic("orders").SubscribeActor(owner)
			require.ErrorIs(t, err, vivid.ErrorActorDeaded)
			select {
			case <-freshSub.Done():
				t.Fatal("old owner removed replacement subscription")
			default:
			}
			clone := fresh.Clone()
			cloned, err := s.Cluster().Topic("cloned").SubscribeActor(&eventStreamContext{ref: clone, logger: s.Logger()})
			require.NoError(t, err)
			cloned.Close()
			s.Kill(fresh, false)
			select {
			case <-freshSub.Done():
			case <-time.After(time.Second):
				t.Fatal("fresh subscription leaked")
			}
			s.topics.mu.Lock()
			require.Empty(t, s.topics.owners)
			s.topics.mu.Unlock()
		})
	}
	s := topicTestSystem(t, "topics-rollback")
	var saved vivid.TopicSubscription
	_, err := s.ActorOf(vivid.NewPrelaunchActor(func(ctx vivid.PrelaunchContext) error {
		var err error
		saved, err = s.Cluster().Topic("orders").SubscribeActor(ctx)
		if err != nil {
			return err
		}
		return context.Canceled
	}))
	require.Error(t, err)
	require.NotNil(t, saved)
	select {
	case <-saved.Done():
	default:
		t.Fatal("creation rollback leaked subscription")
	}
}
func TestTopic_ReservedCapacityAndDecodeFailure(t *testing.T) {
	s := topicTestSystem(t, "topics-limits")
	all, err := s.Cluster().Topic("orders").Subscribe(vivid.WithTopicSubscriptionCapacity(topicPendingLimit))
	require.NoError(t, err)
	_, err = s.Cluster().Topic("other").Subscribe(vivid.WithTopicSubscriptionCapacity(1))
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	all.Close()
	tiny, err := s.Cluster().Topic("orders").Subscribe(vivid.WithTopicSubscriptionCapacity(1))
	require.NoError(t, err)
	response := s.topics.accept(&wire.Publish{Cluster: "topics-limits", Instance: s.topics.instance, Topic: "orders", Data: []byte{1}})
	require.Equal(t, wire.Accepted, response.Status)
	_, err = tiny.Next(context.Background())
	require.Error(t, err)
	select {
	case <-tiny.Done():
	default:
		t.Fatal("decode failure must close subscription")
	}
	s.topics.mu.Lock()
	require.Zero(t, s.topics.capacity)
	require.Zero(t, s.topics.pending)
	s.topics.mu.Unlock()
}
func TestTopic_StreamPublisher(t *testing.T) {
	a := topicTestSystem(t, "topics-sink")
	b := topicTestSystem(t, "topics-sink", a.Ref().GetAddress())
	topicTestView(t, a, 2)
	sub, err := b.Cluster().Topic("orders").Subscribe(vivid.WithTopicSubscriptionCapacity(2))
	require.NoError(t, err)
	defer sub.Close()
	err = vivid.StreamFromSlice([]*topicTestMessage{{Value: 1}, {Value: 2}}).ToTopic(context.Background(), a.Cluster().Topic("orders"))
	require.NoError(t, err)
	for _, value := range []int{1, 2} {
		event := topicTestNext(t, sub)
		require.Equal(t, value, event.Message().(*topicTestMessage).Value)
		event.Ack()
	}
}

func TestTopic_TCPPartitionRecovery(t *testing.T) {
	// 复用仅负责 TCP 握手转发和断链的夹具，不创建协调节点或 WAL。
	network := &raftRuntimeNetwork{addresses: make(map[string]uint64), isolated: make(map[uint64]bool), links: make(map[*raftRuntimeLink]bool)}
	t.Cleanup(func() {
		network.mu.Lock()
		network.closed = true
		for _, listener := range network.listeners {
			_ = listener.Close()
		}
		for link := range network.links {
			link.close()
		}
		network.mu.Unlock()
		network.wg.Wait()
	})
	startNode := func(id uint64, seeds ...string) *System {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		backend := admissionSystemAddress(t)
		network.mu.Lock()
		network.addresses[listener.Addr().String()] = id
		network.listeners = append(network.listeners, listener)
		network.mu.Unlock()
		network.wg.Add(1)
		go network.proxy(listener, backend, id)
		s := NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))), vivid.WithActorSystemRemoting(backend, listener.Addr().String()), vivid.WithActorSystemRemotingOption(vivid.WithActorSystemRemotingReconnect(0, 10*time.Millisecond, 10*time.Millisecond, 1, false)), vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("topics-partition"), vivid.WithActorSystemClusterSeeds(seeds...), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(20*time.Millisecond), vivid.WithActorSystemClusterGracefulShutdownTimeout(100*time.Millisecond)), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("topic-test", new(topicTestMessage)) })))
		require.NoError(t, s.Start())
		t.Cleanup(func() { _ = s.Stop(3 * time.Second) })
		require.NoError(t, s.clusterReady(time.Second).Wait())
		return s
	}
	a := startNode(1)
	b := startNode(2, a.Ref().GetAddress())
	topicTestView(t, a, 2)
	sub, err := b.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	defer sub.Close()
	_, err = a.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 1})
	require.NoError(t, err)
	topicTestNext(t, sub).Ack()
	network.partition(2)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	result, err := a.Cluster().Topic("orders").Publish(ctx, &topicTestMessage{Value: 2})
	cancel()
	require.ErrorIs(t, err, vivid.ErrorTopicOutcomeUnknown)
	require.Len(t, result.Nodes, 2)
	network.mu.Lock()
	require.Positive(t, network.rejected)
	network.mu.Unlock()
	network.partition()
	// 原发布已返回未知，恢复阶段仅用只读 Probe 确认链路可用，不重投旧业务。
	remote, _ := a.CreateRef(b.Ref().GetAddress(), b.gossipRef.GetPath())
	require.Eventually(t, func() bool {
		probe, err := a.Probe(remote, 100*time.Millisecond).Result()
		return err == nil && probe.Available
	}, 3*time.Second, 20*time.Millisecond)
	_, err = a.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 3})
	require.NoError(t, err)
	require.Equal(t, 3, topicTestNext(t, sub).Message().(*topicTestMessage).Value)
}

func TestTopic_GossipRestartRefreshesTargetInstance(t *testing.T) {
	s := topicTestSystem(t, "topics-gossip-restart")
	sub, err := s.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	defer sub.Close()
	before, err := s.clusterSnapshot(time.Second).Result()
	require.NoError(t, err)
	s.AdvancedTell(true, s.gossipRef, &RestartMessage{Reason: "refresh topic instance"})
	require.Eventually(t, func() bool {
		snapshot, err := s.clusterSnapshot(time.Second).Result()
		return err == nil && snapshot.LocalID() != before.LocalID()
	}, time.Second, time.Millisecond)
	data := vivid.NewWriter()
	require.NoError(t, s.codec.Encode(data, &topicTestMessage{Value: 1}))
	result := s.topics.accept(&wire.Publish{Cluster: "topics-gossip-restart", Instance: before.LocalID(), Topic: "orders", Data: data.Bytes()})
	require.Equal(t, wire.Stale, result.Status)
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &topicTestMessage{Value: 2})
	require.NoError(t, err)
	require.Equal(t, 2, topicTestNext(t, sub).Message().(*topicTestMessage).Value)
}

// panicTopicMessage 的框架编码仍合法，仅在消费者独立解码时失败。
type panicTopicMessage struct{}

func (*panicTopicMessage) Encode(*vivid.Writer, any) error { return nil }
func (*panicTopicMessage) Decode(*vivid.Reader, any) error { panic("business decoder failed") }
func TestTopic_DecoderPanicClosesSubscription(t *testing.T) {
	s := NewSystem(vivid.WithActorSystemRemoting(admissionSystemAddress(t)), vivid.WithActorSystemLogger(log.NewSilentLogger()), vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("topics-codec-panic"), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGracefulShutdownTimeout(100*time.Millisecond)), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(r vivid.MessageRegistry) { r.RegisterMessage("panic-test", new(panicTopicMessage)) })))
	require.NoError(t, s.Start())
	t.Cleanup(func() { require.NoError(t, s.Stop(3*time.Second)) })
	sub, err := s.Cluster().Topic("orders").Subscribe()
	require.NoError(t, err)
	_, err = s.Cluster().Topic("orders").Publish(context.Background(), &panicTopicMessage{})
	require.NoError(t, err)
	_, err = sub.Next(context.Background())
	require.ErrorContains(t, err, "business decoder failed")
	select {
	case <-sub.Done():
	default:
		t.Fatal("decoder panic leaked subscription")
	}
	s.topics.mu.Lock()
	require.Zero(t, s.topics.pending)
	require.Zero(t, s.topics.bytes)
	s.topics.mu.Unlock()
}
