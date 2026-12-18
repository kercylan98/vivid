package delivery

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/topic"
	"github.com/kercylan98/vivid/pkg/observability"
)

type RPC func(context.Context, *Request) (*Response, error)
type Encoder func(vivid.Message) ([]byte, error)
type entry struct {
	data        []byte
	receipt     *receipt
	observation *producerObservation
	admittedAt  time.Time
	restored    bool
}
type receipt struct {
	attempts    atomic.Uint64
	id          string
	sequence    uint64
	done        chan struct{}
	err         error
	observation *producerObservation
}

func (r *receipt) ProducerID() string    { return r.id }
func (r *receipt) Sequence() uint64      { return r.sequence }
func (r *receipt) Done() <-chan struct{} { return r.done }
func (r *receipt) Wait(ctx context.Context) (err error) {
	var started time.Time
	if r.observation != nil {
		started = time.Now()
		defer func() {
			if err == nil || ctx == nil || ctx.Err() == nil {
				return
			}
			phase, reason := observability.PhaseCancel, observability.ReasonCancelled
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				phase, reason = observability.PhaseTimeout, observability.ReasonTimeout
			}
			wait := *r.observation
			wait.started = started
			wait.record(r, phase, observability.OutcomeUnknown, reason, true)
		}()
	}
	if ctx == nil {
		return vivid.ErrorIllegalArgument
	}
	select {
	case <-r.done:
		return r.err
	default:
	}
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
		return vivid.ErrorDeliveryOutcomeUnknown.With(ctx.Err())
	}
}

// Producer 将编码后的独立负载保存在有界队列；网络故障不改变序号及负载。
type Producer struct {
	mu                    sync.Mutex
	options               vivid.DeliveryProducerOptions
	id, address, consumer string
	confirmed             uint64
	queue                 []*entry
	bytes                 int
	terminal, last        error
	box                   *Outbox
	ctx                   context.Context
	cancel                context.CancelFunc
	done, wake            chan struct{}
	admission             chan struct{}
	rpc                   RPC
	encode                Encoder
	observer              *observability.Observer
	attempts              atomic.Uint64
}

func NewProducer(parent context.Context, address, consumer string, o vivid.DeliveryProducerOptions, rpc RPC, encode Encoder, observers ...*observability.Observer) (*Producer, error) {
	state := Snapshot{ID: uuid.NewString(), Address: address, Consumer: consumer}
	var box *Outbox
	var err error
	if o.OutboxPath != "" {
		box, state, err = OpenOutbox(o.OutboxPath, address, consumer)
		if err != nil {
			return nil, vivid.ErrorDeliveryStorage.With(err)
		}
	}
	p := &Producer{options: o, id: state.ID, address: address, consumer: consumer, confirmed: state.Confirmed, box: box, done: make(chan struct{}), wake: make(chan struct{}, 1), admission: make(chan struct{}, 1), rpc: rpc, encode: encode}
	if len(observers) > 0 && observers[0] != nil && observers[0].Mode() != observability.Off {
		p.observer = observers[0]
	}
	p.ctx, p.cancel = context.WithCancel(parent)
	for i, data := range state.Entries {
		r := p.receipt(state.Confirmed + uint64(i) + 1)
		observation := p.observe(parent)
		r.observation = observation
		observation.record(r, observability.PhaseRestore, observability.OutcomeUnknown, observability.ReasonNone, false)
		p.queue = append(p.queue, &entry{data: data, receipt: r, observation: observation})
		if p.observer != nil {
			p.queue[len(p.queue)-1].admittedAt = time.Now()
			p.queue[len(p.queue)-1].restored = true
		}
		p.bytes += len(data)
	}
	if len(p.queue) > o.Capacity || p.bytes > o.MaxBytes {
		p.cancel()
		box.Close()
		return nil, vivid.ErrorDeliveryOverloaded
	}
	p.publishPressureLocked()
	go p.run()
	return p, nil
}
func (p *Producer) receipt(seq uint64) *receipt {
	return &receipt{id: p.id, sequence: seq, done: make(chan struct{})}
}
func (p *Producer) Done() <-chan struct{} { return p.done }
func (p *Producer) Err() error            { p.mu.Lock(); defer p.mu.Unlock(); return p.terminal }
func (p *Producer) Close() error {
	p.cancel()
	<-p.done
	err := p.Err()
	if errors.Is(err, vivid.ErrorDeliveryClosed) {
		return nil
	}
	return err
}
func (p *Producer) Stats() vivid.DeliveryProducerStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return vivid.DeliveryProducerStats{Pending: len(p.queue), PendingBytes: p.bytes, Confirmed: p.confirmed, LastError: p.last}
}
func (p *Producer) Send(ctx context.Context, message vivid.Message) error {
	r, err := p.Enqueue(ctx, message)
	if err != nil {
		return err
	}
	return r.Wait(ctx)
}

func (p *Producer) Enqueue(ctx context.Context, message vivid.Message) (result vivid.DeliveryReceipt, err error) {
	observation := p.observe(ctx)
	defer func() {
		if err == nil {
			return
		}
		outcome, reason := producerObservationError(err)
		var capturedReceipt *receipt
		if result != nil {
			capturedReceipt, _ = result.(*receipt)
		}
		observation.record(capturedReceipt, observability.PhaseAdmission, outcome, reason, false)
	}()
	if ctx == nil {
		return nil, vivid.ErrorIllegalArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 不为并发编码保留无界任务；调用方在短临界区忙时收到可重试的未接纳拒绝。
	select {
	case p.admission <- struct{}{}:
	default:
		return nil, vivid.ErrorDeliveryOverloaded
	}
	defer func() { <-p.admission }()
	p.mu.Lock()
	err = p.admissionError()
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	data, err := p.encodeSafely(message)
	if err != nil {
		return nil, err
	}
	if len(data) < 1 || len(data) > MaxMessageBytes {
		return nil, vivid.ErrorIllegalArgument.WithMessage("delivery message exceeds 1 MiB")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err = p.admissionError(); err != nil {
		return nil, err
	}
	if len(data) > p.options.MaxBytes-p.bytes {
		return nil, vivid.ErrorDeliveryOverloaded
	}
	seq := p.confirmed + uint64(len(p.queue)) + 1
	if seq >= ^uint64(0)-1 {
		return nil, vivid.ErrorIllegalArgument.WithMessage("delivery sequence exhausted")
	}
	next := &entry{data: data, receipt: p.receipt(seq), observation: observation}
	if p.observer != nil {
		next.admittedAt = time.Now()
	}
	next.receipt.observation = observation
	// Save 失败后不能声称未接纳：替换可能已发生，停止实例并保留磁盘供重新打开。
	if p.box != nil {
		snapshot := p.snapshot()
		snapshot.Entries = append(snapshot.Entries, data)
		if err = p.box.Save(snapshot); err != nil {
			p.terminal = vivid.ErrorDeliveryStorage.With(err)
			p.cancel()
			next.receipt.err = vivid.ErrorDeliveryOutcomeUnknown.With(p.terminal)
			close(next.receipt.done)
			return next.receipt, next.receipt.err
		}
	}
	p.queue = append(p.queue, next)
	p.bytes += len(data)
	p.publishPressureLocked()
	observation.record(next.receipt, observability.PhaseAdmission, observability.OutcomeOK, observability.ReasonNone, false)
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return next.receipt, nil
}
func (p *Producer) admissionError() error {
	if p.ctx.Err() != nil || p.terminal != nil {
		return vivid.ErrorDeliveryClosed.With(p.terminal)
	}
	if len(p.queue) >= p.options.Capacity {
		return vivid.ErrorDeliveryOverloaded
	}
	return nil
}
func (p *Producer) encodeSafely(m vivid.Message) (data []byte, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("delivery encoder panic: %v", v)
		}
	}()
	return p.encode(m)
}
func (p *Producer) snapshot() Snapshot {
	s := Snapshot{ID: p.id, Address: p.address, Consumer: p.consumer, Confirmed: p.confirmed, Entries: make([][]byte, 0, len(p.queue))}
	for _, e := range p.queue {
		s.Entries = append(s.Entries, e.data)
	}
	return s
}
func (p *Producer) acknowledge(seq uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if seq < p.confirmed || seq > p.confirmed+uint64(len(p.queue)) {
		return ErrInvalid
	}
	n := int(seq - p.confirmed)
	if n == 0 {
		return nil
	}
	if p.box != nil {
		s := p.snapshot()
		s.Confirmed = seq
		s.Entries = s.Entries[n:]
		if err := p.box.Save(s); err != nil {
			return vivid.ErrorDeliveryStorage.With(err)
		}
	}
	for _, e := range p.queue[:n] {
		e.observation.record(e.receipt, observability.PhaseComplete, observability.OutcomeOK, observability.ReasonNone, true)
		p.bytes -= len(e.data)
		close(e.receipt.done)
	}
	clear(p.queue[:n])
	p.queue = p.queue[n:]
	p.confirmed = seq
	p.last = nil
	p.publishPressureLocked()
	return nil
}
func (p *Producer) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.terminal == nil {
		p.terminal = vivid.ErrorDeliveryClosed
	}
	if err := p.box.Close(); err != nil {
		p.terminal = vivid.ErrorDeliveryStorage.With(err)
	}
	for _, e := range p.queue {
		e.observation.record(e.receipt, observability.PhaseComplete, observability.OutcomeUnknown, observability.ReasonStopped, true)
		e.receipt.err = vivid.ErrorDeliveryOutcomeUnknown.With(p.terminal)
		close(e.receipt.done)
	}
	p.queue = nil
	p.bytes = 0
	if p.observer != nil {
		p.observer.RemovePressure(observability.PressureDeliveryProducer, p.id)
	}
	close(p.done)
}
func (p *Producer) run() {
	defer p.finish()
	var session string
	var pushed uint64
	var credit uint32
	defer func() {
		p.mu.Lock()
		empty := len(p.queue) == 0
		seq := p.confirmed + 1
		p.mu.Unlock()
		if session != "" && empty {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			attempt := p.beginAttempt(nil, nil, Release)
			_, err := p.rpc(ctx, &Request{Op: Release, Consumer: p.consumer, Producer: p.id, Session: session, Sequence: seq})
			attempt.finish(err)
		}
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-timer.C:
		case <-p.wake:
		}
		if p.ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		seq := p.confirmed + 1
		var data []byte
		var observation *producerObservation
		var activeReceipt *receipt
		if len(p.queue) > 0 {
			data = p.queue[0].data
			observation = p.queue[0].observation
			activeReceipt = p.queue[0].receipt
		}
		p.mu.Unlock()
		op := Poll
		if session == "" {
			op = Open
		} else if len(data) > 0 && pushed != seq && uint32(len(data)) <= credit {
			op = Push
		}
		request := &Request{Op: op, Consumer: p.consumer, Producer: p.id, Session: session, Sequence: seq}
		if op == Push {
			request.Data = data
		}
		parent := p.ctx
		if observation != nil {
			parent = observability.ContextWithTrace(parent, observation.trace)
		}
		call, cancel := context.WithTimeout(parent, time.Second)
		attempt := p.beginAttempt(observation, activeReceipt, op)
		response, err := p.rpc(call, request)
		cancel()
		immediate := false
		if err == nil {
			if response == nil || response.Consumer != p.consumer || response.Producer != p.id || response.Sequence != seq || response.Code < Ready || response.Code > Closed {
				err = ErrInvalid
			} else {
				switch response.Code {
				case Ready, Pending, Confirmed:
					if !topic.ValidName(response.Session) || session != "" && response.Session != session {
						err = ErrInvalid
						break
					}
					session = response.Session
					credit = response.Credit
					if response.Confirmed >= seq {
						// 一个生产者只发送队头，不能接受超前确认。
						if len(data) == 0 || response.Confirmed != seq {
							err = ErrInvalid
							break
						}
						if err = p.acknowledge(seq); err != nil {
							p.mu.Lock()
							p.terminal = err
							p.mu.Unlock()
							p.cancel()
							attempt.finish(err)
							return
						}
						pushed = 0
						immediate = true
					} else if response.Confirmed != seq-1 {
						err = ErrInvalid
					} else if response.Code == Pending {
						pushed = seq
					} else if response.Code == Ready {
						pushed = 0
						immediate = len(data) > 0 && uint32(len(data)) <= credit
						if len(data) > 0 && uint32(len(data)) > credit {
							err = vivid.ErrorDeliveryOverloaded
						}
					} else {
						err = ErrInvalid
					}
				case Busy:
					credit = 0
					err = vivid.ErrorDeliveryOverloaded
				case Missing, Stale, Closed:
					session = ""
					pushed = 0
					err = vivid.ErrorDeliveryStale
				case Invalid:
					err = ErrInvalid
				}
			}
		}
		p.mu.Lock()
		p.last = err
		p.mu.Unlock()
		attempt.finish(err)
		// timer 每轮只设置一次；即时成功也响应取消，网络失败按固定有界节奏重试。
		delay := p.options.RetryInterval
		p.mu.Lock()
		idle := len(p.queue) == 0
		p.mu.Unlock()
		if idle {
			delay = 20 * time.Second
		}
		if immediate {
			delay = 0
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(delay)
	}
}
