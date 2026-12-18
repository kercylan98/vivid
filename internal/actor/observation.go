package actor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
)

// 观测状态只保存值；查询不访问正在执行的 Actor、消息或行为栈。
type actorObservation struct {
	metricsOnly          bool
	metrics              *actorMetricBindings
	mu                   sync.Mutex
	owner                *Context
	snapshot             observability.ActorSnapshot
	queueKnown           bool
	outcome              observability.Outcome
	reason               observability.Reason
	started              time.Time
	requestID, messageID string
	trace                observability.TraceContext
}

var observationInstanceID atomic.Uint64

type observedEnvelop struct {
	vivid.Envelop
	trace                observability.TraceContext
	requestID, messageID string
	queuedAt             time.Time
}

func (e *observedEnvelop) UnwrapEnvelop() vivid.Envelop                   { return e.Envelop }
func (e *observedEnvelop) ObservationContext() observability.TraceContext { return e.trace }
func (e *observedEnvelop) ObservationRequestID() string                   { return e.requestID }
func (e *observedEnvelop) ObservationMessageID() string                   { return e.messageID }

// WithEnvelop 复制元数据而不修改已经投递或暂存的信封。
func (e *observedEnvelop) WithEnvelop(inner vivid.Envelop) vivid.Envelop {
	copy := *e
	copy.Envelop = inner
	return &copy
}

func compactObservationEnvelop(e vivid.Envelop) vivid.Envelop {
	if outer, ok := e.(*metricEnvelop); ok {
		inner := outer.Envelop
		for {
			next, ok := inner.(*metricEnvelop)
			if !ok {
				break
			}
			inner = next.Envelop
		}
		return outer.WithEnvelop(inner)
	}
	outer, ok := e.(*observedEnvelop)
	if !ok {
		return e
	}
	inner := outer.Envelop
	for {
		next, ok := inner.(*observedEnvelop)
		if !ok {
			break
		}
		inner = next.Envelop
	}
	return outer.WithEnvelop(inner)
}

type observationCarrier interface {
	ObservationContext() observability.TraceContext
	ObservationRequestID() string
	ObservationMessageID() string
}

func envelopObservation(e vivid.Envelop) (observability.TraceContext, string, string) {
	for depth := 0; e != nil && depth < 8; depth++ {
		if carrier, ok := e.(observationCarrier); ok {
			return carrier.ObservationContext(), carrier.ObservationRequestID(), carrier.ObservationMessageID()
		}
		wrapped, ok := e.(interface{ UnwrapEnvelop() vivid.Envelop })
		if !ok {
			break
		}
		e = wrapped.UnwrapEnvelop()
	}
	return observability.TraceContext{}, "", ""
}

func (c *Context) initObservation() {
	if c.system.observer == nil {
		return
	}
	if c.system.observer.Mode() == observability.Metrics {
		c.observation = &actorObservation{owner: c, metricsOnly: true, metrics: newActorMetricBindings(c.system.observer)}
		c.observation.metrics.spawnPending.Record(0)
		return
	}
	c.observation = &actorObservation{owner: c, snapshot: observability.ActorSnapshot{
		InstanceID: fmt.Sprintf("%s/%d", c.system.observer.SystemID(), observationInstanceID.Add(1)),
		Path:       c.ref.GetPath(), Type: c.system.observer.ActorType(c.actor), Epoch: 1,
		Lifecycle: "initializing", Stage: "prelaunch", QueueCapacity: int64(c.options.MailboxCapacity),
	}}
	c.observation.publishLocked()
	c.observeStage(observability.KindActor, observability.PhaseSpawn, observability.OutcomePending, observability.ReasonNone, 0)
}

func (c *Context) attachObservation() {
	if c.observation == nil {
		return
	}
	m := c.mailbox
	if virtual, ok := m.(*virtualMailbox); ok {
		m = virtual.Mailbox
	}
	switch m.(type) {
	case *mailbox.UnboundedMailbox, *mailbox.BoundedMailbox:
		queue := m.(interface{ SetObserver(mailbox.QueueObserver) })
		c.observation.queueKnown = true
		queue.SetObserver(c.observation)
	}
	c.observation.mu.Lock()
	c.observation.snapshot.DepthKnown = c.observation.queueKnown
	if activation, ok := c.VirtualActivation(); ok {
		c.observation.snapshot.VirtualKind, c.observation.snapshot.VirtualName = activation.Kind, activation.Name
		c.observation.snapshot.Group, c.observation.snapshot.Generation = activation.Group, activation.Generation
	}
	c.observation.initializePressureLocked()
	c.observation.publishLocked()
	c.observation.mu.Unlock()
}

func (a *actorObservation) publishLocked() {
	if a.metricsOnly {
		return
	}
	a.snapshot.UpdatedAt = time.Now()
	a.owner.system.observer.UpdateActor(a.snapshot)
}

func (a *actorObservation) Enqueued(e vivid.Envelop) vivid.Envelop {
	if a.metricsOnly {
		a.metrics.enqueue.Record(0)
		return &metricEnvelop{Envelop: e, queuedAt: time.Now()}
	}
	trace, requestID, messageID := envelopObservation(e)
	if a.owner.system.observer.Mode() >= observability.Diagnostics && !trace.IsValid() {
		trace = a.owner.system.observer.NewContext(trace)
		messageID = trace.SpanString()
	}
	wrapped := &observedEnvelop{Envelop: e, trace: trace, requestID: requestID, messageID: messageID, queuedAt: time.Now()}
	a.mu.Lock()
	a.snapshot.Pending++
	a.publishLocked()
	a.mu.Unlock()
	a.record(trace, requestID, messageID, observability.KindMessage, observability.PhaseEnqueue, observability.OutcomeOK, observability.ReasonNone, 0, false)
	return wrapped
}

func (a *actorObservation) Started(e vivid.Envelop) {
	if a.metricsOnly {
		a.started = time.Now()
		a.outcome, a.reason = observability.OutcomeOK, observability.ReasonNone
		wait := time.Duration(0)
		if timed, ok := e.(*metricEnvelop); ok {
			wait = a.started.Sub(timed.queuedAt)
		}
		a.metrics.mailboxStart.Record(wait)
		return
	}
	trace, requestID, messageID := envelopObservation(e)
	now := time.Now()
	var wait time.Duration
	if wrapped, ok := e.(*observedEnvelop); ok {
		wait = now.Sub(wrapped.queuedAt)
	}
	messageType := a.owner.system.observer.MessageType(e.Message())
	a.mu.Lock()
	if a.queueKnown && a.snapshot.Pending > 0 {
		a.snapshot.Pending--
	}
	a.trace, a.requestID, a.messageID = trace, requestID, messageID
	a.started, a.outcome, a.reason = now, observability.OutcomeOK, observability.ReasonNone
	a.snapshot.Stage, a.snapshot.ProcessingSince = "dispatching", now
	a.snapshot.CurrentMessage = messageType
	a.snapshot.CurrentRequestID, a.snapshot.CurrentTrace = requestID, trace
	if _, ok := e.Message().(*vivid.OnLaunch); ok {
		a.snapshot.Lifecycle = "starting"
	}
	if _, ok := e.Message().(*RestartMessage); ok {
		a.snapshot.Lifecycle = "restarting"
		a.snapshot.Epoch++
	}
	if _, ok := e.Message().(*vivid.OnKill); ok {
		a.snapshot.Lifecycle = "stopping"
	}
	a.publishLocked()
	a.mu.Unlock()
	a.record(trace, requestID, messageID, observability.KindMessage, observability.PhaseStart, observability.OutcomeOK, observability.ReasonNone, wait, false)
}

func (a *actorObservation) Finished(e vivid.Envelop) {
	if a.metricsOnly {
		a.record(observability.TraceContext{}, "", "", observability.KindMessage, observability.PhaseReturn, a.outcome, a.reason, time.Since(a.started), false)
		return
	}
	a.mu.Lock()
	trace, requestID, messageID, started, outcome, reason := a.trace, a.requestID, a.messageID, a.started, a.outcome, a.reason
	a.snapshot.Stage, a.snapshot.ProcessingSince = "idle", time.Time{}
	a.snapshot.CurrentMessage, a.snapshot.CurrentRequestID = "", ""
	a.snapshot.CurrentTrace = observability.TraceContext{}
	if a.queueKnown {
		a.snapshot.Paused = a.owner.mailbox.IsPaused()
	}
	switch atomic.LoadInt32(&a.owner.state) {
	case running:
		a.snapshot.Lifecycle = "running"
	case killing:
		a.snapshot.Lifecycle = "stopping"
	case killed:
		a.snapshot.Lifecycle = "stopped"
	}
	if a.owner.zombie {
		a.snapshot.Lifecycle = "zombie"
	}
	a.trace, a.requestID, a.messageID = observability.TraceContext{}, "", ""
	a.publishLocked()
	a.mu.Unlock()
	a.record(trace, requestID, messageID, observability.KindMessage, observability.PhaseReturn, outcome, reason, time.Since(started), false)
}

func (a *actorObservation) record(trace observability.TraceContext, requestID, messageID string, kind observability.Kind, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, duration time.Duration, terminal bool) {
	layer := ""
	if kind == observability.KindMessage {
		layer = "mailbox"
	}
	a.recordLayer(trace, requestID, messageID, kind, phase, outcome, reason, duration, terminal, layer, "")
}

func (a *actorObservation) recordLayer(trace observability.TraceContext, requestID, messageID string, kind observability.Kind, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, duration time.Duration, terminal bool, layer, messageType string) {
	a.rememberPressureError(trace, requestID, messageID, kind, phase, outcome, reason)
	if a.metricsOnly && a.metrics.record(kind, phase, layer, outcome, reason, duration) {
		return
	}
	a.owner.system.observer.Record(observability.Event{Context: trace, RequestID: requestID, MessageID: messageID,
		ActorID: a.snapshot.InstanceID, ActorPath: a.snapshot.Path, ActorType: a.snapshot.Type,
		Kind: kind, Phase: phase, Outcome: outcome, Reason: reason, Duration: duration, Terminal: terminal, Layer: layer, MessageType: messageType})
}

// handlerObservation 保留栈上的阶段起点，不为每次行为调用分配捕获闭包。
type handlerObservation struct {
	trace                             observability.TraceContext
	requestID, messageID, messageType string
	started                           time.Time
}

func (c *Context) beginBehaviorObservation() handlerObservation {
	a := c.observation
	messageType := c.system.observer.MessageType(c.Message())
	a.mu.Lock()
	stage := handlerObservation{trace: a.trace, requestID: a.requestID, messageID: a.messageID,
		messageType: messageType, started: time.Now()}
	a.snapshot.Stage = "handling"
	a.publishLocked()
	a.mu.Unlock()
	a.recordLayer(stage.trace, stage.requestID, stage.messageID, observability.KindMessage, observability.PhaseStart, observability.OutcomeOK, observability.ReasonNone, 0, false, "handler", stage.messageType)
	return stage
}

func (c *Context) finishBehaviorObservation(stage handlerObservation) {
	a := c.observation
	a.mu.Lock()
	outcome, reason := a.outcome, a.reason
	a.mu.Unlock()
	a.recordLayer(stage.trace, stage.requestID, stage.messageID, observability.KindMessage, observability.PhaseReturn, outcome, reason, time.Since(stage.started), false, "handler", stage.messageType)
}

func (c *Context) observationMetadata() (observability.TraceContext, string, string) {
	if c.observation == nil || c.observation.metricsOnly {
		return observability.TraceContext{}, "", ""
	}
	a := c.observation
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.trace, a.requestID, a.messageID
}
func (c *Context) observationTrace() observability.TraceContext {
	trace, _, _ := c.observationMetadata()
	return trace
}
func (c *Context) Observation() observability.TraceContext { return c.observationTrace() }
func (c *Context) MarkObservation(outcome observability.Outcome, reason observability.Reason) {
	if c.observation == nil {
		return
	}
	a := c.observation
	a.mu.Lock()
	a.outcome, a.reason = outcome, reason
	a.snapshot.Reason = reason
	a.mu.Unlock()
}
func (c *Context) observeCaptured(trace observability.TraceContext, requestID, messageID string, kind observability.Kind, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, duration time.Duration) {
	if c.observation != nil {
		c.observation.record(trace, requestID, messageID, kind, phase, outcome, reason, duration, false)
	}
}
func (c *Context) observeStage(kind observability.Kind, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, duration time.Duration) {
	trace, requestID, messageID := c.observationMetadata()
	c.observeCaptured(trace, requestID, messageID, kind, phase, outcome, reason, duration)
}
func (c *Context) observationAsyncPending(delta int) {
	if c.observation == nil {
		return
	}
	a := c.observation
	a.mu.Lock()
	a.snapshot.AsyncPending += delta
	a.updateAsyncPressureLocked()
	a.publishLocked()
	a.mu.Unlock()
}
func (c *Context) observePanic() {
	c.MarkObservation(observability.OutcomeError, observability.ReasonPanic)
}

func (c *Context) observationOutcome() (observability.Outcome, observability.Reason) {
	if c.observation == nil {
		return observability.OutcomeOK, observability.ReasonNone
	}
	a := c.observation
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.outcome, a.reason
}

func (c *Context) observationStage(stage string) {
	if c.observation == nil || c.observation.metricsOnly {
		return
	}
	a := c.observation
	a.mu.Lock()
	a.snapshot.Stage = stage
	a.publishLocked()
	a.mu.Unlock()
}

func (c *Context) observationPaused(paused bool) {
	if c.observation == nil {
		return
	}
	a := c.observation
	a.mu.Lock()
	a.snapshot.Paused = paused
	a.publishLocked()
	a.mu.Unlock()
	phase := observability.PhaseResume
	if paused {
		phase = observability.PhasePause
	}
	c.observeStage(observability.KindActor, phase, observability.OutcomeOK, observability.ReasonNone, 0)
}
func (c *Context) observeDiscard(e vivid.Envelop) {
	trace, requestID, messageID := envelopObservation(e)
	c.MarkObservation(observability.OutcomeDiscarded, observability.ReasonStopped)
	c.observeCaptured(trace, requestID, messageID, observability.KindMessage, observability.PhaseDiscard, observability.OutcomeDiscarded, observability.ReasonStopped, 0)
}

func observationError(err error) (observability.Outcome, observability.Reason) {
	switch {
	case err == nil:
		return observability.OutcomeOK, observability.ReasonNone
	case errors.Is(err, vivid.ErrorFutureTimeout), errors.Is(err, context.DeadlineExceeded):
		return observability.OutcomeTimeout, observability.ReasonTimeout
	case errors.Is(err, context.Canceled):
		return observability.OutcomeCancelled, observability.ReasonCancelled
	case errors.Is(err, vivid.ErrorMailboxOverloaded), errors.Is(err, vivid.ErrorRemotingReceiveOverloaded):
		return observability.OutcomeRejected, observability.ReasonCapacity
	case errors.Is(err, vivid.ErrorActorDeaded), errors.Is(err, vivid.ErrorActorSystemStopped):
		return observability.OutcomeError, observability.ReasonStopped
	default:
		return observability.OutcomeError, observability.ReasonOther
	}
}

func (c *Context) newObservedEnvelop(system bool, sender, recipient vivid.ActorRef, message vivid.Message, parent observability.TraceContext, requestID string) *observedEnvelop {
	trace := observability.TraceContext{}
	if c.system.observer.Mode() >= observability.Diagnostics {
		trace = c.system.observer.NewContext(parent)
	}
	messageID := ""
	if trace.IsValid() {
		messageID = trace.SpanString()
	}
	return &observedEnvelop{Envelop: mailbox.NewEnvelop(system, sender, recipient, message), trace: trace, requestID: requestID, messageID: messageID}
}

// tellObserved 仅在启用时使用；后台任务必须显式传入捕获的身份。
func (c *Context) tellObserved(system bool, sender, recipient vivid.ActorRef, message vivid.Message, trace observability.TraceContext, requestID, messageID string) error {
	e := c.newObservedEnvelop(system, sender, recipient, message, trace, requestID)
	c.observeCaptured(e.trace, e.requestID, e.messageID, observability.KindMessage, observability.PhaseSend, observability.OutcomePending, observability.ReasonNone, 0)
	if recipient.IsVirtual() {
		return c.system.dispatchVirtualObserved(system, sender, recipient, message, nil, e.trace, e.requestID, e.messageID)
	}
	c.enqueueToMailbox(recipient, e)
	return nil
}

func (c *Context) askObserved(system bool, sender, recipient vivid.ActorRef, message vivid.Message, parent observability.TraceContext, f *future.Future[vivid.Message]) {
	e := c.newObservedEnvelop(system, sender, recipient, message, parent, "")
	if e.trace.IsValid() {
		e.requestID = e.trace.TraceString() + "/" + e.trace.SpanString()
	}
	trace, requestID, messageID := e.trace, e.requestID, e.messageID
	started := time.Now()
	c.observation.record(e.trace, e.requestID, e.messageID, observability.KindRequest, observability.PhaseSend, observability.OutcomePending, observability.ReasonNone, 0, false)
	f.Observe(func(_ vivid.Message, err error) {
		outcome, reason := observationError(err)
		phase := observability.PhaseComplete
		if outcome == observability.OutcomeTimeout {
			phase = observability.PhaseTimeout
		}
		if outcome == observability.OutcomeCancelled {
			phase = observability.PhaseCancel
		}
		c.observation.record(trace, requestID, messageID, observability.KindRequest, phase, outcome, reason, time.Since(started), true)
	})
	if recipient.IsVirtual() {
		if err := c.system.dispatchVirtualObserved(system, sender, recipient, message, f, e.trace, e.requestID, e.messageID); err != nil {
			f.Close(err)
		}
	} else {
		c.enqueueToMailbox(recipient, e)
	}
}

func (c *Context) observeLateReply(e vivid.Envelop) {
	if c.observation == nil || c.observation.metricsOnly || e.Receiver() == nil || e.Receiver().GetPath() == c.ref.GetPath() {
		return
	}
	trace, requestID, messageID := envelopObservation(e)
	if requestID == "" {
		return
	}
	page := c.system.observer.FindRequests(observability.Query{RequestID: requestID})
	if len(page.Requests) == 1 && page.Requests[0].Terminal {
		c.observeCaptured(trace, requestID, messageID, observability.KindRequest, observability.PhaseReply, observability.OutcomeLate, observability.ReasonNone, 0)
	}
}

// 系统入口可并发调用，不从根 Actor 的当前消息借用因果身份。
func (s *System) Ask(recipient vivid.ActorRef, message vivid.Message, timeout ...time.Duration) vivid.Future[vivid.Message] {
	return s.Context.askWithSenderObservation(false, s.ref, recipient, message, observability.TraceContext{}, timeout...)
}

func (s *System) askObservedContext(ctx context.Context, recipient vivid.ActorRef, message vivid.Message, timeout ...time.Duration) vivid.Future[vivid.Message] {
	return s.Context.askWithSenderObservation(false, s.ref, recipient, message, observability.TraceFromContext(ctx), timeout...)
}

func (s *System) Tell(recipient vivid.ActorRef, message vivid.Message) {
	if s.observer == nil {
		s.Context.Tell(recipient, message)
		return
	}
	s.tellObservation(recipient, message)
}

// tellObservation 将诊断身份和日志处理保留在启用观测的分支。
func (s *System) tellObservation(recipient vivid.ActorRef, message vivid.Message) {
	if s.observer.Mode() == observability.Metrics || recipient == nil {
		s.Context.Tell(recipient, message)
		return
	}
	if err := s.Context.tellObserved(false, s.ref, recipient, message, observability.TraceContext{}, "", ""); err != nil {
		s.Logger().Error("failed to tell", log.String("recipient", recipient.GetPath()), log.Any("error", err))
	}
}

func (s *System) TellSelf(message vivid.Message) {
	if s.observer == nil {
		s.Context.TellSelf(message)
		return
	}
	s.tellSelfObservation(message)
}

func (s *System) tellSelfObservation(message vivid.Message) {
	if s.observer.Mode() == observability.Metrics {
		s.Context.TellSelf(message)
		return
	}
	_ = s.Context.tellObserved(false, s.ref, s.ref, message, observability.TraceContext{}, "", "")
}

// 纯指标路径只携带排队起点，不生成身份、不保存类型或 Actor 快照。
type metricEnvelop struct {
	vivid.Envelop
	queuedAt time.Time
}

func (e *metricEnvelop) UnwrapEnvelop() vivid.Envelop { return e.Envelop }
func (e *metricEnvelop) WithEnvelop(inner vivid.Envelop) vivid.Envelop {
	copy := *e
	copy.Envelop = inner
	return &copy
}

func (c *Context) recordMetricMessage(phase observability.Phase) {
	if phase == observability.PhaseSend {
		c.observation.metrics.send.Record(0)
		return
	}
	c.observation.record(observability.TraceContext{}, "", "", observability.KindMessage, phase, observability.OutcomeOK, observability.ReasonNone, 0, false)
}
func (c *Context) finishMetricBehavior(started time.Time) {
	a := c.observation
	a.recordLayer(observability.TraceContext{}, "", "", observability.KindMessage, observability.PhaseReturn, a.outcome, a.reason, time.Since(started), false, "handler", "")
}
func (c *Context) observeMetricFuture(f *future.Future[vivid.Message]) {
	started := time.Now()
	c.observation.record(observability.TraceContext{}, "", "", observability.KindRequest, observability.PhaseSend, observability.OutcomePending, observability.ReasonNone, 0, false)
	f.Observe(func(_ vivid.Message, err error) {
		outcome, reason := observationError(err)
		phase := observability.PhaseComplete
		if outcome == observability.OutcomeTimeout {
			phase = observability.PhaseTimeout
		}
		if outcome == observability.OutcomeCancelled {
			phase = observability.PhaseCancel
		}
		c.observation.record(observability.TraceContext{}, "", "", observability.KindRequest, phase, outcome, reason, time.Since(started), true)
	})
}
