package actor

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kercylan98/vivid"
	wire "github.com/kercylan98/vivid/internal/delivery"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/kercylan98/vivid/internal/topic"
	"github.com/kercylan98/vivid/pkg/observability"
)

const deliverySessionTTL = time.Minute

type deliveryBroker struct {
	system                                         *System
	mu                                             sync.Mutex
	closed                                         bool
	consumers                                      map[string]*deliveryConsumer
	sessions                                       map[string]*deliverySession
	owners                                         map[*eventStreamLifetime]map[*deliveryConsumer]struct{}
	capacity, bytes, pending, loaded               int
	producerCount, producerCapacity, producerBytes int
	nextSweep                                      time.Time
	ctx                                            context.Context
	cancel                                         context.CancelFunc
	workers                                        sync.WaitGroup
	ingress                                        deliveryIngress
}
type deliveryConsumer struct {
	broker                     *deliveryBroker
	name                       string
	options                    vivid.DeliveryConsumerOptions
	sessions                   map[string]*deliverySession
	queue                      []*deliveryEvent
	pending, bytes             int
	notify, done               chan struct{}
	owner                      *eventStreamLifetime
	closed, reading, actor     bool
	restarting                 bool
	pressureHead, pressureTail *deliveryEvent
}
type deliverySession struct {
	waiter       vivid.ActorRef
	consumer     *deliveryConsumer
	id, producer string
	confirmed    uint64
	event        *deliveryEvent
	expires      time.Time
}
type deliveryEvent struct {
	readAttempts               atomic.Uint64
	session                    *deliverySession
	sequence                   uint64
	data                       []byte
	message                    vivid.Message
	done                       chan struct{}
	confirmed, invalid         bool
	observation                *channelObservation
	admittedAt                 time.Time
	pressurePrev, pressureNext *deliveryEvent
}

func newDeliveryBroker(s *System) *deliveryBroker {
	b := &deliveryBroker{system: s, consumers: make(map[string]*deliveryConsumer), sessions: make(map[string]*deliverySession), owners: make(map[*eventStreamLifetime]map[*deliveryConsumer]struct{})}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.ingress.broker = b
	return b
}
func (s *System) Delivery() vivid.ReliableDelivery { return s.deliveries }
func (b *deliveryBroker) available() error {
	b.system.statusLock.Lock()
	status := b.system.status
	b.system.statusLock.Unlock()
	switch status {
	case ready, starting:
		return vivid.ErrorActorSystemNotStarted
	case stopping, stop:
		return vivid.ErrorActorSystemStopped
	}
	return nil
}
func (b *deliveryBroker) Consumer(name string, options ...vivid.DeliveryConsumerOption) (vivid.DeliveryConsumer, error) {
	return b.consumer(name, nil, options...)
}
func (b *deliveryBroker) ConsumerActor(name string, owner vivid.EventStreamContext, options ...vivid.DeliveryConsumerOption) (vivid.DeliveryConsumer, error) {
	if owner == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	ref, ok := owner.Ref().(*Ref)
	if !ok || ref == nil || ref.events == nil || ref.events.scope != b.system.eventStreamScope {
		return nil, vivid.ErrorIllegalArgument
	}
	return b.consumer(name, ref, options...)
}
func (b *deliveryBroker) consumer(name string, ref *Ref, options ...vivid.DeliveryConsumerOption) (vivid.DeliveryConsumer, error) {
	if !topic.ValidName(name) {
		return nil, vivid.ErrorIllegalArgument
	}
	o := vivid.DeliveryConsumerOptions{Capacity: 64, MaxBytes: 1 << 20}
	for _, fn := range options {
		if fn != nil {
			fn(&o)
		}
	}
	if o.Capacity < 1 || o.Capacity > wire.MaxPending || o.MaxBytes < 1 || o.MaxBytes > wire.MaxBytes {
		return nil, vivid.ErrorIllegalArgument
	}
	if err := b.available(); err != nil {
		return nil, err
	}
	c := &deliveryConsumer{broker: b, name: name, options: o, sessions: make(map[string]*deliverySession), notify: make(chan struct{}, 1), done: make(chan struct{}), actor: ref != nil}
	if ref != nil {
		c.owner = ref.events
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, vivid.ErrorActorSystemStopped
	}
	if c.owner != nil && c.owner.closed.Load() {
		b.mu.Unlock()
		return nil, vivid.ErrorActorDeaded
	}
	if b.consumers[name] != nil {
		b.mu.Unlock()
		return nil, vivid.ErrorIllegalArgument.WithMessage("delivery consumer already exists")
	}
	if len(b.consumers) >= 128 || o.Capacity > wire.MaxPending-b.capacity || o.MaxBytes > wire.MaxBytes-b.bytes {
		b.mu.Unlock()
		return nil, vivid.ErrorDeliveryOverloaded
	}
	b.consumers[name] = c
	c.publishPressureLocked()
	if ref != nil {
		owner := b.system.consumerOwner(ref)
		c.restarting = owner != nil && atomic.LoadInt32(&owner.state) != running
	}
	b.capacity += o.Capacity
	b.bytes += o.MaxBytes
	if c.owner != nil {
		if b.owners[c.owner] == nil {
			b.owners[c.owner] = make(map[*deliveryConsumer]struct{})
		}
		b.owners[c.owner][c] = struct{}{}
		b.workers.Add(1)
	}
	b.mu.Unlock()
	if ref != nil {
		go c.forward(ref)
	}
	return c, nil
}
func (b *deliveryBroker) Producer(address, name string, options ...vivid.DeliveryProducerOption) (vivid.DeliveryProducer, error) {
	if !topic.ValidName(name) {
		return nil, vivid.ErrorIllegalArgument
	}
	if err := b.available(); err != nil {
		return nil, err
	}
	if address == "" {
		address = b.system.Ref().GetAddress()
	}
	target, err := b.system.CreateRef(address, wire.Path)
	if err != nil {
		return nil, err
	}
	address = target.GetAddress()
	o := vivid.DeliveryProducerOptions{Capacity: 64, MaxBytes: 1 << 20, RetryInterval: 100 * time.Millisecond}
	for _, fn := range options {
		if fn != nil {
			fn(&o)
		}
	}
	if o.Capacity < 1 || o.Capacity > wire.MaxPending || o.MaxBytes < 1 || o.MaxBytes > wire.MaxBytes || o.RetryInterval < 10*time.Millisecond || o.RetryInterval > 5*time.Second {
		return nil, vivid.ErrorIllegalArgument
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, vivid.ErrorActorSystemStopped
	}
	if b.producerCount >= 64 || o.Capacity > wire.MaxPending-b.producerCapacity || o.MaxBytes > wire.MaxBytes-b.producerBytes {
		b.mu.Unlock()
		return nil, vivid.ErrorDeliveryOverloaded
	}
	b.producerCount++
	b.producerCapacity += o.Capacity
	b.producerBytes += o.MaxBytes
	b.workers.Add(1)
	b.mu.Unlock()
	release := func() {
		b.mu.Lock()
		b.producerCount--
		b.producerCapacity -= o.Capacity
		b.producerBytes -= o.MaxBytes
		b.mu.Unlock()
		b.workers.Done()
	}
	p, err := wire.NewProducer(b.ctx, address, name, o, func(ctx context.Context, r *wire.Request) (*wire.Response, error) {
		timeout := time.Second
		if deadline, ok := ctx.Deadline(); ok {
			timeout = time.Until(deadline)
		}
		future := b.system.askObservedContext(ctx, target, r, timeout)
		stop := context.AfterFunc(ctx, func() { future.Close(ctx.Err()) })
		defer stop()
		result, err := future.Result()
		if err != nil {
			return nil, err
		}
		response, ok := result.(*wire.Response)
		if !ok {
			return nil, wire.ErrInvalid
		}
		return response, nil
	}, b.encode, b.system.observer)
	if err != nil {
		release()
		return nil, err
	}
	go func() { <-p.Done(); release() }()
	if b.ctx.Err() != nil {
		p.Close()
		return nil, vivid.ErrorActorSystemStopped
	}
	return p, nil
}
func (b *deliveryBroker) encode(message vivid.Message) ([]byte, error) {
	w := serialization.GetWriter()
	defer serialization.PutWriter(w)
	if err := b.system.codec.Encode(w, message); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}
func (b *deliveryBroker) decode(data []byte) (message vivid.Message, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("delivery decoder panic: %v", p)
		}
	}()
	r := serialization.GetReader(data, b.system.codec.DecodeLimits())
	defer serialization.PutReader(r)
	return b.system.codec.Decode(r)
}
func (c *deliveryConsumer) Done() <-chan struct{} { return c.done }
func (c *deliveryConsumer) Close()                { b := c.broker; b.mu.Lock(); defer b.mu.Unlock(); c.closeLocked() }
func (c *deliveryConsumer) closeLocked() {
	if c.closed {
		return
	}
	c.closed = true
	for _, session := range c.sessions {
		c.broker.dropSession(session)
	}
	delete(c.broker.consumers, c.name)
	c.broker.capacity -= c.options.Capacity
	c.broker.bytes -= c.options.MaxBytes
	if c.owner != nil {
		delete(c.broker.owners[c.owner], c)
		if len(c.broker.owners[c.owner]) == 0 {
			delete(c.broker.owners, c.owner)
		}
	}
	clear(c.queue)
	c.queue = nil
	close(c.done)
	if c.broker.system.observer != nil {
		c.broker.system.observer.RemovePressure(observability.PressureDeliveryConsumer, c.name)
	}
}
func (b *deliveryBroker) closeOwner(owner *eventStreamLifetime) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.owners[owner] {
		c.closeLocked()
	}
}

// restartOwner 保留消费者登记，撤销旧业务实例的会话与确认资格。
// 生产者按原身份和序号重建会话，恢复前不接纳新的事件。
func (b *deliveryBroker) restartOwner(owner *eventStreamLifetime) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.owners[owner] {
		c.restarting = true
		for _, session := range c.sessions {
			b.dropSession(session)
		}
	}
}

func (b *deliveryBroker) resumeOwner(owner *eventStreamLifetime) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.owners[owner] {
		c.restarting = false
	}
}

// valid 也在邮箱执行前核对，已经入队的旧事件不能进入重启后的业务实例。
func (e *deliveryEvent) valid() bool {
	b := e.session.consumer.broker
	b.mu.Lock()
	defer b.mu.Unlock()
	return !e.invalid && !e.session.consumer.closed
}
func (b *deliveryBroker) close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		b.cancel()
		for _, c := range b.consumers {
			c.closeLocked()
		}
	}
	b.mu.Unlock()
}
func (b *deliveryBroker) dropSession(s *deliverySession) {
	if e := s.event; e != nil {
		e.observation.record(observability.KindDelivery, observability.PhaseDiscard, observability.OutcomeDiscarded, observability.ReasonUnavailable, true)
		e.invalid = true
		c := s.consumer
		c.pending--
		c.bytes -= len(e.data)
		b.pending--
		b.loaded -= len(e.data)
		c.pressureReleasedLocked(e)
		close(e.done)
		s.event = nil
		// 清除尚未交付的队列项，过期会话不能挤占新会话的队列空间。
		for i, v := range c.queue {
			if v == e {
				copy(c.queue[i:], c.queue[i+1:])
				c.queue[len(c.queue)-1] = nil
				c.queue = c.queue[:len(c.queue)-1]
				break
			}
		}
	}
	delete(s.consumer.sessions, s.producer)
	delete(b.sessions, s.id)
}
func (b *deliveryBroker) sweep(now time.Time) {
	if now.Before(b.nextSweep) {
		return
	}
	b.nextSweep = now.Add(time.Second)
	for _, s := range b.sessions {
		if !now.Before(s.expires) {
			b.dropSession(s)
		}
	}
}
func (e *deliveryEvent) Message() vivid.Message { return e.message }
func (e *deliveryEvent) ProducerID() string     { return e.session.producer }
func (e *deliveryEvent) Sequence() uint64       { return e.sequence }
func (e *deliveryEvent) Confirm() error {
	s := e.session
	c := s.consumer
	b := c.broker
	b.mu.Lock()
	if e.confirmed {
		b.mu.Unlock()
		return nil
	}
	if e.invalid || c.closed || b.sessions[s.id] != s {
		b.mu.Unlock()
		return vivid.ErrorDeliveryStale
	}
	if !time.Now().Before(s.expires) {
		b.dropSession(s)
		b.mu.Unlock()
		return vivid.ErrorDeliveryStale
	}
	e.confirmed = true
	e.observation.record(observability.KindDelivery, observability.PhaseComplete, observability.OutcomeOK, observability.ReasonNone, true)
	s.confirmed = e.sequence
	s.event = nil
	c.pending--
	c.bytes -= len(e.data)
	b.pending--
	b.loaded -= len(e.data)
	c.pressureReleasedLocked(e)
	close(e.done)
	waiter := s.waiter
	s.waiter = nil
	response := &wire.Response{Code: wire.Confirmed, Consumer: c.name, Producer: s.producer, Session: s.id, Sequence: e.sequence, Confirmed: e.sequence}
	if c.pending < c.options.Capacity && b.pending < wire.MaxPending {
		response.Credit = uint32(min(wire.MaxMessageBytes, c.options.MaxBytes-c.bytes, wire.MaxBytes-b.loaded))
	}
	b.mu.Unlock()
	// 确认直接唤醒在途请求；超时请求已失效时，由下次相同序号请求读取确认水位。
	if waiter != nil {
		b.system.Tell(waiter, response)
	}
	return nil
}

func (c *deliveryConsumer) Next(ctx context.Context) (vivid.DeliveryEvent, error) {
	return c.next(ctx, false)
}
func (c *deliveryConsumer) next(ctx context.Context, actor bool) (vivid.DeliveryEvent, error) {
	if ctx == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := c.broker
	b.mu.Lock()
	if c.closed {
		b.mu.Unlock()
		return nil, vivid.ErrorDeliveryClosed
	}
	if c.reading || c.actor != actor {
		b.mu.Unlock()
		return nil, vivid.ErrorIllegalArgument.WithMessage("delivery consumer requires one reader")
	}
	c.reading = true
	b.mu.Unlock()
	defer func() { b.mu.Lock(); c.reading = false; b.mu.Unlock() }()
	for {
		b.mu.Lock()
		if c.closed {
			b.mu.Unlock()
			return nil, vivid.ErrorDeliveryClosed
		}
		b.sweep(time.Now())
		var event *deliveryEvent
		if len(c.queue) > 0 {
			event = c.queue[0]
			c.queue[0] = nil
			c.queue = c.queue[1:]
		}
		b.mu.Unlock()
		if event != nil {
			message, err := b.decode(event.data)
			if err != nil {
				c.Close()
				return nil, err
			}
			event.message = message
			b.mu.Lock()
			invalid := event.invalid || c.closed
			b.mu.Unlock()
			if invalid {
				continue
			}
			event.observation.record(observability.KindDelivery, observability.PhaseReceive, observability.OutcomeOK, observability.ReasonNone, true)
			if event.observation != nil {
				event.observation.recordAttempt(observability.KindDelivery, observability.PhaseReceive, event.readAttempts.Add(1))
			}
			return event, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
			return nil, vivid.ErrorDeliveryClosed
		case <-c.notify:
		}
	}
}
func (c *deliveryConsumer) forward(ref *Ref) {
	defer c.broker.workers.Done()
	for {
		event, err := c.next(context.Background(), true)
		if err != nil {
			return
		}
		select {
		case <-c.done:
			return
		default:
		}
		if !c.broker.system.forwardConsumer(ref, event, c.done, event.(*deliveryEvent).done) {
			select {
			case <-c.done:
				return
			default:
			}
			c.broker.mu.Lock()
			invalid := event.(*deliveryEvent).invalid
			c.broker.mu.Unlock()
			if invalid {
				continue
			}
			c.Close()
			return
		}
		select {
		case <-c.done:
			return
		case <-event.(*deliveryEvent).done:
		}
	}
}

// accept 是无额外邮箱积压的有界协议入口，业务回调始终在锁外运行。
func (b *deliveryBroker) accept(p *wire.Request) *wire.Response { return b.acceptFrom(p, nil) }
func (b *deliveryBroker) acceptFrom(p *wire.Request, waiter vivid.ActorRef) *wire.Response {
	return b.acceptObserved(p, waiter, b.system.observeChannel(nil))
}
func (b *deliveryBroker) acceptObserved(p *wire.Request, waiter vivid.ActorRef, observation *channelObservation) *wire.Response {
	r := &wire.Response{Code: wire.Invalid}
	if p == nil {
		return r
	}
	r.Consumer = p.Consumer
	r.Producer = p.Producer
	r.Sequence = p.Sequence
	defer func() {
		if p.Op != wire.Push {
			return
		}
		outcome, reason := observability.OutcomeRejected, observability.ReasonOther
		switch r.Code {
		case wire.Busy:
			reason = observability.ReasonCapacity
		case wire.Missing:
			reason = observability.ReasonNotFound
		case wire.Closed:
			reason = observability.ReasonStopped
		case wire.Stale:
			reason = observability.ReasonUnavailable
		case wire.Invalid:
		default:
			return
		}
		observation.record(observability.KindDelivery, observability.PhaseReject, outcome, reason, false)
	}()
	if !p.Valid() {
		return r
	}
	if observation != nil {
		captured := *observation
		captured.messageID = fmt.Sprintf("%s/%d", p.Producer, p.Sequence)
		observation = &captured
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		r.Code = wire.Closed
		return r
	}
	now := time.Now()
	b.sweep(now)
	c := b.consumers[p.Consumer]
	if c == nil {
		r.Code = wire.Missing
		return r
	}
	if c.restarting {
		r.Code = wire.Busy
		return r
	}
	s := c.sessions[p.Producer]
	if p.Op == wire.Open {
		if s == nil {
			if len(b.sessions) >= wire.MaxSessions {
				r.Code = wire.Busy
				return r
			}
			s = &deliverySession{consumer: c, id: uuid.NewString(), producer: p.Producer, confirmed: p.Sequence - 1}
			c.sessions[p.Producer] = s
			b.sessions[s.id] = s
		}
	} else if s == nil || s.id != p.Session {
		r.Code = wire.Stale
		return r
	}
	if !now.Before(s.expires) && !s.expires.IsZero() {
		b.dropSession(s)
		r.Code = wire.Stale
		return r
	}
	s.expires = now.Add(deliverySessionTTL)
	r.Session = s.id
	r.Confirmed = s.confirmed
	if p.Sequence <= s.confirmed {
		r.Code = wire.Confirmed
		return r
	}
	if p.Sequence != s.confirmed+1 {
		r.Code = wire.Invalid
		return r
	}
	if p.Op == wire.Release {
		if s.event != nil {
			r.Code = wire.Pending
		} else {
			b.dropSession(s)
			r.Code = wire.Closed
		}
		return r
	}
	if s.event != nil {
		r.Code = wire.Pending
		if waiter != nil {
			s.waiter = waiter
			return nil
		}
		return r
	}
	r.Code = wire.Ready
	if c.pending < c.options.Capacity && c.bytes < c.options.MaxBytes && b.pending < wire.MaxPending && b.loaded < wire.MaxBytes {
		r.Credit = uint32(min(wire.MaxMessageBytes, c.options.MaxBytes-c.bytes, wire.MaxBytes-b.loaded))
	}
	if p.Op != wire.Push {
		return r
	}
	if r.Credit == 0 || len(p.Data) > c.options.MaxBytes-c.bytes || len(p.Data) > wire.MaxBytes-b.loaded {
		r.Code = wire.Busy
		return r
	}
	event := &deliveryEvent{session: s, sequence: p.Sequence, data: p.Data, done: make(chan struct{}), observation: observation}
	observation.record(observability.KindDelivery, observability.PhaseAdmission, observability.OutcomeOK, observability.ReasonNone, false)
	s.event = event
	c.pending++
	c.bytes += len(p.Data)
	b.pending++
	b.loaded += len(p.Data)
	c.pressureAdmittedLocked(event)
	c.queue = append(c.queue, event)
	select {
	case c.notify <- struct{}{}:
	default:
	}
	r.Code = wire.Pending
	r.Credit = 0
	if waiter != nil {
		s.waiter = waiter
		return nil
	}
	return r
}

type deliveryIngress struct{ broker *deliveryBroker }

func (*deliveryIngress) Pause()         {}
func (*deliveryIngress) Resume()        {}
func (*deliveryIngress) IsPaused() bool { return false }
func (m *deliveryIngress) Enqueue(e vivid.Envelop) {
	p, ok := e.Message().(*wire.Request)
	if !ok || p == nil || e.Sender() == nil || e.System() || e.Receiver() == nil || e.Receiver().GetAddress() != m.broker.system.Ref().GetAddress() || e.Receiver().GetPath() != wire.Path {
		return
	}
	if response := m.broker.acceptObserved(p, e.Sender(), m.broker.system.observeChannel(e)); response != nil {
		m.broker.system.Tell(e.Sender(), response)
	}
}
