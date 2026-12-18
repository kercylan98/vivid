package actor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	wire "github.com/kercylan98/vivid/internal/topic"
	"github.com/kercylan98/vivid/pkg/observability"
)

const (
	topicSubscriptionLimit = 1024
	topicPendingLimit      = 32768
	topicBytesLimit        = 16 << 20
	topicPublishLimit      = 64
)

type clusterTopic struct {
	broker *topicBroker
	name   string
}
type topicBroker struct {
	system         *System
	mu             sync.Mutex
	instance       string
	closed         bool
	subscriptions  map[*topicSubscription]struct{}
	owners         map[*eventStreamLifetime]map[*topicSubscription]struct{}
	capacity       int
	pending, bytes int
	slots          chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	workers        sync.WaitGroup
	ingress        topicIngress
}
type topicSubscription struct {
	pressureID                 string
	pressureHead, pressureTail *topicEvent
	broker                     *topicBroker
	name                       string
	owner                      *eventStreamLifetime
	options                    vivid.TopicSubscriptionOptions
	queue                      chan *topicEvent
	done                       chan struct{}
	closed                     bool
	actor                      bool
	reading                    bool
	pending                    map[*topicEvent]struct{}
	bytes                      int
}
type topicEvent struct {
	admittedAt                 time.Time
	pressurePrev, pressureNext *topicEvent
	sub                        *topicSubscription
	data                       []byte
	message                    vivid.Message
	acked                      chan struct{}
	observation                *channelObservation
}

func newTopicBroker(s *System) *topicBroker {
	b := &topicBroker{system: s, subscriptions: make(map[*topicSubscription]struct{}), owners: make(map[*eventStreamLifetime]map[*topicSubscription]struct{}), slots: make(chan struct{}, topicPublishLimit)}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.ingress.broker = b
	return b
}

func (c *cluster) Topic(name string) vivid.Topic {
	return &clusterTopic{broker: c.system.topics, name: name}
}

func (t *clusterTopic) Subscribe(options ...vivid.TopicSubscriptionOption) (vivid.TopicSubscription, error) {
	return t.subscribe(nil, options...)
}

func (t *clusterTopic) SubscribeActor(owner vivid.EventStreamContext, options ...vivid.TopicSubscriptionOption) (vivid.TopicSubscription, error) {
	if owner == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	ref, ok := owner.Ref().(*Ref)
	if !ok || ref == nil || ref.events == nil || ref.events.scope != t.broker.system.eventStreamScope {
		return nil, vivid.ErrorIllegalArgument
	}
	return t.subscribe(ref, options...)
}

func (b *topicBroker) available() error {
	s := b.system
	s.statusLock.Lock()
	status := s.status
	s.statusLock.Unlock()
	switch status {
	case ready, starting:
		return vivid.ErrorActorSystemNotStarted
	case stopping, stop:
		return vivid.ErrorActorSystemStopped
	}
	if s.options.ClusterOptions == nil {
		return vivid.ErrorClusterNotEnabled
	}
	return nil
}

func (t *clusterTopic) subscribe(ref *Ref, options ...vivid.TopicSubscriptionOption) (vivid.TopicSubscription, error) {
	if !wire.ValidName(t.name) {
		return nil, vivid.ErrorIllegalArgument
	}
	o := vivid.TopicSubscriptionOptions{Capacity: 64, MaxBytes: 1 << 20}
	for _, option := range options {
		if option != nil {
			option(&o)
		}
	}
	if o.Capacity < 1 || o.Capacity > topicPendingLimit || o.MaxBytes < 1 || o.MaxBytes > topicBytesLimit {
		return nil, vivid.ErrorIllegalArgument
	}
	b := t.broker
	if err := b.available(); err != nil {
		return nil, err
	}
	sub := &topicSubscription{broker: b, name: t.name, options: o, actor: ref != nil}
	if ref != nil {
		sub.owner = ref.events
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, vivid.ErrorActorSystemStopped
	}
	if sub.owner != nil && sub.owner.closed.Load() {
		b.mu.Unlock()
		return nil, vivid.ErrorActorDeaded
	}
	if len(b.subscriptions) >= topicSubscriptionLimit || o.Capacity > topicPendingLimit-b.capacity {
		b.mu.Unlock()
		return nil, vivid.ErrorTopicOverloaded
	}
	sub.queue = make(chan *topicEvent, o.Capacity)
	sub.done = make(chan struct{})
	sub.pending = make(map[*topicEvent]struct{})
	b.subscriptions[sub] = struct{}{}
	if b.system.observer.Enabled() {
		sub.ensurePressureIDLocked()
		sub.publishPressureLocked()
	}
	b.capacity += o.Capacity
	if sub.owner != nil {
		if b.owners[sub.owner] == nil {
			b.owners[sub.owner] = make(map[*topicSubscription]struct{})
		}
		b.owners[sub.owner][sub] = struct{}{}
	}
	if ref != nil {
		b.workers.Add(1)
	}
	b.mu.Unlock()
	if ref != nil {
		go sub.forward(ref)
	}
	return sub, nil
}

func (s *topicSubscription) Done() <-chan struct{} { return s.done }

func (s *topicSubscription) Close() { b := s.broker; b.mu.Lock(); s.closeLocked(); b.mu.Unlock() }

func (s *topicSubscription) closeLocked() {
	if s.closed {
		return
	}
	s.closed = true
	delete(s.broker.subscriptions, s)
	s.broker.capacity -= s.options.Capacity
	if s.owner != nil {
		delete(s.broker.owners[s.owner], s)
		if len(s.broker.owners[s.owner]) == 0 {
			delete(s.broker.owners, s.owner)
		}
	}
	for event := range s.pending {
		s.releaseLocked(event, true)
	}
	for len(s.queue) > 0 {
		<-s.queue
	}
	close(s.done)
	if s.broker.system.observer != nil {
		s.broker.system.observer.RemovePressure(observability.PressureTopicSubscription, s.pressureID)
	}
}

func (s *topicSubscription) releaseLocked(e *topicEvent, discarded bool) {
	if _, ok := s.pending[e]; !ok {
		return
	}
	delete(s.pending, e)
	s.bytes -= len(e.data)
	s.broker.pending--
	s.broker.bytes -= len(e.data)
	s.pressureReleasedLocked(e)
	close(e.acked)
	if discarded {
		e.observation.record(observability.KindTopic, observability.PhaseDiscard, observability.OutcomeDiscarded, observability.ReasonStopped, true)
	} else {
		e.observation.record(observability.KindTopic, observability.PhaseComplete, observability.OutcomeOK, observability.ReasonNone, true)
	}
	// 事件可在 Ack 后由业务继续持有，不修改其负载或 Message。
}

func (e *topicEvent) Topic() string { return e.sub.name }

func (e *topicEvent) Message() vivid.Message { return e.message }

func (e *topicEvent) Ack() {
	b := e.sub.broker
	b.mu.Lock()
	e.sub.releaseLocked(e, false)
	b.mu.Unlock()
}

func (e *topicEvent) valid() bool {
	b := e.sub.broker
	b.mu.Lock()
	defer b.mu.Unlock()
	_, pending := e.sub.pending[e]
	return pending
}

func (s *topicSubscription) Next(ctx context.Context) (vivid.TopicEvent, error) {
	return s.next(ctx, false)
}

func (s *topicSubscription) next(ctx context.Context, actor bool) (vivid.TopicEvent, error) {
	if ctx == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := s.broker
	b.mu.Lock()
	if s.closed {
		b.mu.Unlock()
		return nil, vivid.ErrorTopicClosed
	}
	if s.actor != actor || s.reading {
		b.mu.Unlock()
		return nil, vivid.ErrorIllegalArgument.WithMessage("topic subscription requires one consumer")
	}
	s.reading = true
	b.mu.Unlock()
	defer func() { b.mu.Lock(); s.reading = false; b.mu.Unlock() }()
	var event *topicEvent
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		return nil, vivid.ErrorTopicClosed
	case event = <-s.queue:
	}
	b.mu.Lock()
	closed := s.closed
	b.mu.Unlock()
	if closed {
		return nil, vivid.ErrorTopicClosed
	}
	message, err := b.decode(event.data)
	if err != nil {
		b.mu.Lock()
		s.releaseLocked(event, true)
		b.mu.Unlock()
		s.Close()
		return nil, err
	}
	event.message = message
	event.observation.record(observability.KindTopic, observability.PhaseReceive, observability.OutcomeOK, observability.ReasonNone, true)
	return event, nil
}

func (s *topicSubscription) forward(ref *Ref) {
	defer s.broker.workers.Done()
	for {
		event, err := s.next(context.Background(), true)
		if err != nil {
			return
		}
		select {
		case <-s.done:
			return
		default:
		}
		// 每个订阅最多一条进入 Actor 邮箱，显式 Ack 后再继续。
		if !s.broker.system.forwardConsumer(ref, event, s.done, event.(*topicEvent).acked) {
			select {
			case <-s.done:
				return
			case <-event.(*topicEvent).acked:
				continue
			default:
			}
			s.Close()
			return
		}
		select {
		case <-s.done:
			return
		case <-event.(*topicEvent).acked:
		}
	}
}

func (b *topicBroker) closeOwner(owner *eventStreamLifetime) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.owners[owner] {
		sub.closeLocked()
	}
}

// restartOwner 保留订阅并释放旧实例的未确认事件；临时广播不跨业务重启重放。
func (b *topicBroker) restartOwner(owner *eventStreamLifetime) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.owners[owner] {
		for event := range sub.pending {
			sub.releaseLocked(event, true)
		}
		for len(sub.queue) > 0 {
			<-sub.queue
		}
	}
}

func (b *topicBroker) close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		b.cancel()
		// 取消发布等待，订阅在同一边界关闭。
		for sub := range b.subscriptions {
			sub.closeLocked()
		}
	}
	b.mu.Unlock()
}

// accept 在同一锁内核对所有本地订阅额度，节点内全部接纳或全部拒绝。
// 发布负载已拥有独立编码字节，订阅者读取时分别解码，彼此不共享可变消息。
func (b *topicBroker) accept(p *wire.Publish) *wire.Result {
	return b.acceptObserved(p, b.system.observeChannel(nil))
}
func (b *topicBroker) acceptObserved(p *wire.Publish, observation *channelObservation) *wire.Result {
	if p == nil {
		return &wire.Result{Status: wire.Invalid}
	}
	r := &wire.Result{Cluster: p.Cluster, Instance: p.Instance, Topic: p.Topic, Status: wire.Accepted}
	defer func() {
		outcome, reason := observability.OutcomeOK, observability.ReasonNone
		switch r.Status {
		case wire.Overloaded:
			outcome, reason = observability.OutcomeRejected, observability.ReasonCapacity
		case wire.Stopped:
			outcome, reason = observability.OutcomeRejected, observability.ReasonStopped
		case wire.Stale:
			outcome, reason = observability.OutcomeRejected, observability.ReasonUnavailable
		case wire.Invalid:
			outcome, reason = observability.OutcomeRejected, observability.ReasonOther
		}
		observation.record(observability.KindTopic, observability.PhaseAdmission, outcome, reason, true)
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed:
		r.Status = wire.Stopped
		return r
	case !p.Valid() || b.system.options.ClusterOptions == nil || p.Cluster != b.system.options.ClusterOptions.Name:
		r.Status = wire.Invalid
		return r
	case p.Instance != b.instance:
		r.Status = wire.Stale
		return r
	}
	count := 0
	for sub := range b.subscriptions {
		if sub.name != p.Topic {
			continue
		}
		if len(sub.pending) >= sub.options.Capacity || len(p.Data) > sub.options.MaxBytes-sub.bytes {
			r.Status = wire.Overloaded
			return r
		}
		count++
	}
	if count > topicPendingLimit-b.pending || count > 0 && len(p.Data) > (topicBytesLimit-b.bytes)/count {
		r.Status = wire.Overloaded
		return r
	}
	var links [observability.MaxEventLinks]observability.TraceContext
	var linked, totalLinked int
	for sub := range b.subscriptions {
		if sub.name != p.Topic {
			continue
		}
		event := &topicEvent{sub: sub, data: p.Data, acked: make(chan struct{}), observation: observation.child()}
		if event.observation != nil && event.observation.trace.IsValid() {
			if linked < len(links) {
				links[linked] = event.observation.trace
				linked++
			}
			totalLinked++
		}
		sub.pending[event] = struct{}{}
		sub.bytes += len(p.Data)
		b.pending++
		b.bytes += len(p.Data)
		sub.pressureAdmittedLocked(event)
		sub.queue <- event
	}
	r.Subscribers = uint32(count)
	if observation != nil {
		observation.observer.Record(observability.Event{Context: observation.trace, MessageID: observation.messageID, RequestID: observation.requestID, Kind: observability.KindTopic, Phase: observability.PhaseRoute, Layer: "publisher", Outcome: observability.OutcomeOK, Links: links, LinkCount: uint8(linked), LinksDropped: uint32(totalLinked - linked)})
	}
	return r
}

type topicIngress struct{ broker *topicBroker }

func (*topicIngress) Pause() {}

func (*topicIngress) Resume() {}

func (*topicIngress) IsPaused() bool { return false }

func (m *topicIngress) Enqueue(e vivid.Envelop) {
	p, ok := e.Message().(*wire.Publish)
	if !ok || p == nil || e.Sender() == nil || e.System() || e.Receiver() == nil || e.Receiver().GetAddress() != m.broker.system.Ref().GetAddress() || e.Receiver().GetPath() != wire.Path {
		return
	}
	r := m.broker.acceptObserved(p, m.broker.system.observeChannel(e))
	m.broker.system.Tell(e.Sender(), r)
}

func (t *clusterTopic) Publish(ctx context.Context, message vivid.Message) (result vivid.TopicPublishResult, err error) {
	observation := t.broker.system.observeChannelParent(observability.TraceFromContext(ctx), nil)
	defer func() {
		outcome, reason := observationError(err)
		if errors.Is(err, vivid.ErrorTopicOverloaded) {
			outcome, reason = observability.OutcomeRejected, observability.ReasonCapacity
		}
		if errors.Is(err, vivid.ErrorTopicOutcomeUnknown) {
			outcome = observability.OutcomeUnknown
		}
		observation.record(observability.KindTopic, observability.PhaseSend, outcome, reason, true)
	}()
	if ctx == nil || !wire.ValidName(t.name) {
		return result, vivid.ErrorIllegalArgument
	}
	if observation != nil {
		ctx = observability.ContextWithTrace(ctx, observation.trace)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	b := t.broker
	if err := b.available(); err != nil {
		return result, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return result, vivid.ErrorActorSystemStopped
	}
	select {
	case b.slots <- struct{}{}:
		b.workers.Add(1)
	default:
		b.mu.Unlock()
		return result, vivid.ErrorTopicOverloaded
	}
	b.mu.Unlock()
	defer func() { <-b.slots; b.workers.Done() }()
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); ok {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	}
	stop := context.AfterFunc(b.system.options.Context, cancel)
	// Topic 关闭早于系统最终 Context 关闭，独立取消所有在途等待。
	stopBroker := context.AfterFunc(b.ctx, cancel)
	defer func() { stop(); stopBroker(); cancel() }()
	writer := serialization.GetWriter()
	err = b.system.codec.Encode(writer, message)
	data := writer.Bytes()
	serialization.PutWriter(writer)
	if err != nil {
		return result, err
	}
	if len(data) > wire.MaxMessageBytes {
		return result, vivid.ErrorIllegalArgument.WithMessage("topic message exceeds 1 MiB")
	}
	snapshot, err := b.system.routingSnapshot(ctx)
	if err != nil {
		return result, err
	}
	members := snapshot.Members()
	// 同地址多个活跃实例时不猜测目标，返回明确的实例冲突。
	targets := make(map[string]vivid.ClusterMember)
	ambiguous := make(map[string]bool)
	for _, member := range members {
		if member.Status != vivid.ClusterMemberStatusUp {
			continue
		}
		if old, ok := targets[member.Address]; ok && old.ID != member.ID {
			ambiguous[member.Address] = true
		}
		targets[member.Address] = member
	}
	nodes := make([]vivid.TopicNodeResult, 0, len(targets))
	for address, member := range targets {
		node := vivid.TopicNodeResult{Address: address, InstanceID: member.ID}
		if ambiguous[address] {
			node.Error = vivid.ErrorTopicStale
		}
		nodes = append(nodes, node)
	}
	slices.SortFunc(nodes, func(a, b vivid.TopicNodeResult) int { return strings.Compare(a.Address, b.Address) })
	// 单次调用最多 8 个传输请求并发，节点数不增加 goroutine 数量。
	var workers sync.WaitGroup
	jobs := make(chan int)
	for range min(8, len(nodes)) {
		workers.Go(func() {
			for i := range jobs {
				node := &nodes[i]
				if node.Error != nil {
					continue
				}
				if err := ctx.Err(); err != nil {
					node.Error = err
					continue
				}
				p := &wire.Publish{Cluster: b.system.options.ClusterOptions.Name, Instance: node.InstanceID, Topic: t.name, Data: data}
				var response *wire.Result
				if node.Address == b.system.Ref().GetAddress() {
					response = b.acceptObserved(p, observation.child())
				} else {
					ref, _ := NewRef(node.Address, wire.Path)
					request := b.system.askObservedContext(ctx, ref, p, 0)
					stop := context.AfterFunc(ctx, func() { request.Close(ctx.Err()) })
					value, err := request.Result()
					stop()
					if err != nil {
						node.Error = errors.Join(vivid.ErrorTopicOutcomeUnknown, err)
						continue
					}
					var ok bool
					response, ok = value.(*wire.Result)
					if !ok || response == nil || response.Cluster != p.Cluster || response.Instance != p.Instance || response.Topic != p.Topic {
						node.Error = vivid.ErrorTopicOutcomeUnknown
						continue
					}
				}
				node.Subscribers = int(response.Subscribers)
				switch response.Status {
				case wire.Accepted:
				case wire.Overloaded:
					node.Error = vivid.ErrorTopicOverloaded
				case wire.Stopped:
					node.Error = vivid.ErrorActorSystemStopped
				case wire.Stale:
					node.Error = vivid.ErrorTopicStale
				case wire.Invalid:
					node.Error = vivid.ErrorIllegalArgument
				default:
					node.Error = vivid.ErrorTopicOutcomeUnknown
				}
			}
		})
	}
	for i := range nodes {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	result.Nodes = nodes
	var failures []error
	for _, node := range nodes {
		if node.Error != nil {
			failures = append(failures, fmt.Errorf("topic node %s: %w", node.Address, node.Error))
		}
	}
	if len(nodes) == 0 {
		failures = append(failures, vivid.ErrorTopicStale)
	}
	return result, errors.Join(failures...)
}

// decode 隔离业务 Codec 的 panic，避免订阅转发任务崩溃进程。
func (b *topicBroker) decode(data []byte) (message vivid.Message, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("topic decoder panic: %v", p)
		}
	}()
	reader := serialization.GetReader(data, b.system.codec.DecodeLimits())
	defer serialization.PutReader(reader)
	return b.system.codec.Decode(reader)
}
