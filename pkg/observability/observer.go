package observability

import (
	"container/list"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/maphash"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

var ErrOptions = errors.New("observability: invalid options")

type retainedEvent struct {
	event      Event
	retainedAt time.Time
	bytes      int
}

type errorRing struct {
	events                        []retainedEvent
	head, length, bytes, maxBytes int
}

type metricKey struct {
	kind    Kind
	phase   Phase
	layer   string
	outcome Outcome
	reason  Reason
}
type missing struct {
	state    Availability
	at       time.Time
	position *list.Element
}

type identityEntry struct{ id string }

// Observer 不保留 Actor 或业务消息对象。所有查询读取独立值快照，不调用目标 Actor。
type Observer struct {
	options               Options
	id                    string
	prefix                [8]byte
	counter               atomic.Uint64
	closed                atomic.Bool
	mu                    sync.Mutex
	sequence              uint64
	events                []retainedEvent
	head, length, bytes   int
	errors                errorRing
	nextMapExpiry         time.Time
	actors                map[string]ActorSnapshot
	pressures             map[pressureKey]PressureSnapshot
	pressureOrder         list.List
	pressurePositions     map[pressureKey]*list.Element
	pressureDirectory     []*pressureDirectoryEntry
	actorOrder            list.List
	actorPositions        map[string]*list.Element
	stoppedOrder          list.List
	stoppedPositions      map[string]*list.Element
	requests              map[string]RequestSnapshot
	requestIndex          []requestIndexEntry
	requestOldest         int
	requestEvictedThrough uint64
	missingActors         map[string]missing
	missingActorOrder     list.List
	missingRequests       map[string]missing
	missingRequestOrder   list.List
	metrics               sync.Map // metricKey -> *metric，登记后不删除
	metricRegistration    sync.Mutex
	metricSeries          int
	seriesOverflow        atomic.Uint64
	truncatedStrings      atomic.Uint64
	typeNames             typeNameCache
	retainedText          *retainedTextCache
	coverage              Coverage
	export                *exportState
}

// New 创建独立观测器。未配置 exporter 时不创建后台协程；Off 模式不分配记录存储。
func New(options Options) (*Observer, error) {
	if err := normalize(&options); err != nil {
		return nil, err
	}
	o := &Observer{options: options}
	if options.Mode == Off {
		return o, nil
	}
	o.retainedText = &retainedTextCache{seed: maphash.MakeSeed()}
	o.pressures = make(map[pressureKey]PressureSnapshot)
	o.pressurePositions = make(map[pressureKey]*list.Element)
	if _, err := rand.Read(o.prefix[:]); err != nil {
		return nil, err
	}
	o.id = options.SystemID
	if o.id == "" {
		o.id = hex.EncodeToString(o.prefix[:])
	}
	if options.Mode >= Diagnostics {
		reserve := min(256, options.MaxEvents/8)
		if options.MaxBytes < 2560 {
			reserve = 0
		}
		o.events = make([]retainedEvent, options.MaxEvents-reserve)
		if reserve > 0 {
			o.errors = errorRing{events: make([]retainedEvent, reserve), maxBytes: options.MaxBytes / 8}
		}
		o.actors = make(map[string]ActorSnapshot)
		o.actorPositions = make(map[string]*list.Element)
		o.stoppedPositions = make(map[string]*list.Element)
		o.requests = make(map[string]RequestSnapshot)
		o.requestIndex = make([]requestIndexEntry, 0, 2*options.MaxRequests)
		o.missingActors = make(map[string]missing)
		o.missingRequests = make(map[string]missing)
	}
	if len(options.Exporters) > 0 && options.Mode >= Diagnostics {
		o.startExport()
	}
	return o, nil
}

func normalize(o *Options) error {
	if o.Mode > Trace || math.IsNaN(o.SampleRate) || o.SampleRate < 0 || o.SampleRate > 1 || len(o.SystemID) > 128 {
		return ErrOptions
	}
	limits := []struct {
		value         *int
		fallback, max int
	}{
		{&o.MaxEvents, 8192, 1 << 20}, {&o.MaxBytes, 8 << 20, 1 << 30},
		{&o.MaxActors, 4096, 4096}, {&o.MaxRequests, 4096, 4096},
		{&o.MaxPressures, 4096, 4096},
		{&o.MaxSeries, 1024, 1 << 16}, {&o.MaxStringBytes, 128, 1024}, {&o.ExportQueue, 256, 1 << 20},
	}
	for _, l := range limits {
		if *l.value < 0 || *l.value > l.max {
			return ErrOptions
		}
		if *l.value == 0 {
			*l.value = l.fallback
		}
	}
	if o.TTL < 0 || o.TTL > 24*time.Hour {
		return ErrOptions
	}
	if o.TTL == 0 {
		o.TTL = time.Minute
	}
	if len(o.DurationBounds) == 0 {
		o.DurationBounds = []time.Duration{time.Microsecond, 10 * time.Microsecond, 100 * time.Microsecond, time.Millisecond, 10 * time.Millisecond, 100 * time.Millisecond, time.Second, 10 * time.Second}
	} else {
		o.DurationBounds = append([]time.Duration(nil), o.DurationBounds...)
	}
	if len(o.DurationBounds) > 64 {
		return ErrOptions
	}
	for i, b := range o.DurationBounds {
		if b <= 0 || i > 0 && b <= o.DurationBounds[i-1] {
			return ErrOptions
		}
	}
	if len(o.Exporters) > 16 {
		return ErrOptions
	}
	for _, e := range o.Exporters {
		if e == nil {
			return ErrOptions
		}
	}
	o.Exporters = append([]Exporter(nil), o.Exporters...)
	o.SystemID = strings.Clone(o.SystemID)
	return nil
}

func (o *Observer) Enabled() bool { return o != nil && o.options.Mode != Off && !o.closed.Load() }
func (o *Observer) Mode() Mode {
	if o == nil {
		return Off
	}
	return o.options.Mode
}
func (o *Observer) SystemID() string {
	if o == nil {
		return ""
	}
	return o.id
}

// NewContext 为一次独立操作生成固定大小的身份，继承有效父链的采样决定。
// Off 路径不读取时钟或随机源，返回零值。
func (o *Observer) NewContext(parent TraceContext) TraceContext {
	if !o.Enabled() {
		return TraceContext{}
	}
	n := o.counter.Add(1)
	var c TraceContext
	span := n ^ binary.BigEndian.Uint64(o.prefix[:])
	if span == 0 {
		n = o.counter.Add(1)
		span = n ^ binary.BigEndian.Uint64(o.prefix[:])
	}
	binary.BigEndian.PutUint64(c.SpanID[:], span)
	if parent.IsValid() {
		c.TraceID, c.ParentSpanID, c.Flags = parent.TraceID, parent.SpanID, parent.Flags&1
	} else {
		copy(c.TraceID[:8], o.prefix[:])
		binary.BigEndian.PutUint64(c.TraceID[8:], n)
		// 顺序采样不访问共享随机源，跨系统使用随机前缀打散。
		mixed := (n ^ binary.BigEndian.Uint64(o.prefix[:])) * 11400714819323198485
		if o.options.Mode == Diagnostics || o.options.SampleRate == 1 || float64(mixed>>11)/float64(uint64(1)<<53) < o.options.SampleRate {
			c.Flags = 1
		}
	}
	return c
}

// Record 只执行有界本地记录。生产者不等待 exporter，也不调用用户编码或格式化方法。
func (o *Observer) Record(event Event) {
	if !o.Enabled() {
		return
	}
	if event.Duration < 0 {
		event.Duration = 0
	}
	event.Kind, event.Phase, event.Outcome, event.Reason = validKind(event.Kind), validPhase(event.Phase), validOutcome(event.Outcome), validReason(event.Reason)
	o.observeMetric(event)
	if o.options.Mode < Diagnostics {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed.Load() {
		return
	}
	if !validEventIdentity(event) {
		o.coverage.Dropped++
		return
	}
	now := time.Now()
	if event.At.IsZero() {
		event.At = now
	}
	o.expire(now)
	event.SystemID = o.id
	o.sequence++
	event.Sequence = o.sequence
	if event.ParentSpanID == [8]byte{} {
		event.ParentSpanID = event.Context.ParentSpanID
	}
	event.RequestID = o.retainTextLocked(event.RequestID)
	if event.RequestID == "" && event.Context.IsValid() {
		event.RequestID = event.Context.SpanString()
	}
	important := importantEvent(event)
	if o.options.Mode == Trace && !event.Context.IsSampled() && !important {
		o.coverage.SampledOut++
		o.updateRequest(event, NotSampled, now)
		return
	}
	event = o.copyEvent(event)
	size := eventSize(event)
	if size > o.options.MaxBytes {
		o.coverage.Dropped++
		return
	}
	if important && len(o.errors.events) > 0 && size <= o.errors.maxBytes {
		for o.errors.length > 0 && (o.errors.length == len(o.errors.events) || o.errors.bytes+size > o.errors.maxBytes) {
			o.removeError(false)
		}
		index := (o.errors.head + o.errors.length) % len(o.errors.events)
		o.errors.events[index] = retainedEvent{event: event, retainedAt: now, bytes: size}
		o.errors.length++
		o.errors.bytes += size
	} else {
		capacity := o.options.MaxBytes - o.errors.maxBytes
		if size > capacity {
			o.coverage.Dropped++
			return
		}
		for o.length > 0 && (o.length == len(o.events) || o.bytes+size > capacity) {
			o.removeOldest(false)
		}
		index := (o.head + o.length) % len(o.events)
		o.events[index] = retainedEvent{event: event, retainedAt: now, bytes: size}
		o.length++
		o.bytes += size
	}
	if o.options.Mode == Trace && !event.Context.IsSampled() {
		o.coverage.UnsampledErrors++
	}
	o.coverage.Recorded++
	o.updateRequest(event, Available, now)
	if o.export != nil {
		o.enqueueExport(event, size)
	}
}

func (o *Observer) text(s string) string {
	return strings.Clone(o.limitText(s))
}

func (o *Observer) limitText(s string) string {
	if len(s) > o.options.MaxStringBytes {
		o.truncatedStrings.Add(1)
		limit := o.options.MaxStringBytes
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		s = s[:limit]
	}
	return s
}

func (o *Observer) copyEvent(e Event) Event {
	e.MessageID, e.ActorID, e.ActorPath = o.retainTextLocked(e.MessageID), o.retainTextLocked(e.ActorID), o.retainTextLocked(e.ActorPath)
	e.AttemptID = o.retainTextLocked(e.AttemptID)
	for i := int(e.LinkCount); i < MaxEventLinks; i++ {
		e.Links[i] = TraceContext{}
	}
	e.ActorType, e.MessageType, e.Peer, e.Layer = o.textLocked(e.ActorType), o.textLocked(e.MessageType), o.textLocked(e.Peer), o.textLocked(e.Layer)
	return e
}

func eventSize(e Event) int {
	return 320 + MaxEventLinks*40 + len(e.AttemptID) + len(e.SystemID) + len(e.RequestID) + len(e.MessageID) + len(e.ActorID) + len(e.ActorPath) + len(e.ActorType) + len(e.MessageType) + len(e.Peer) + len(e.Layer)
}

func (o *Observer) observeMetric(e Event) {
	key := metricKey{kind: e.Kind, phase: e.Phase, layer: NormalizeMetricLayer(e.Layer), outcome: e.Outcome, reason: e.Reason}
	value, ok := o.metrics.Load(key)
	overflow := false
	if !ok {
		value, overflow = o.registerMetric(key)
	}
	if overflow {
		saturatingIncrement(&o.seriesOverflow)
	}
	m := value.(*metric)
	m.record(&m.shards[m.next.Add(1)%metricShardCount], e.Duration)
}

func (o *Observer) registerMetric(key metricKey) (*metric, bool) {
	o.metricRegistration.Lock()
	defer o.metricRegistration.Unlock()
	if value, ok := o.metrics.Load(key); ok {
		return value.(*metric), false
	}
	// 首次登记才进入共享锁；已登记系列只访问自身的计量锁。
	overflow := o.metricSeries >= o.options.MaxSeries-1
	if overflow {
		key = metricKey{kind: KindSystem, phase: Phase("other"), layer: "other", outcome: OutcomeUnknown, reason: ReasonOther}
		if value, ok := o.metrics.Load(key); ok {
			return value.(*metric), true
		}
	} else {
		o.metricSeries++
	}
	m := newMetric(o.options.DurationBounds)
	o.metrics.Store(key, m)
	return m, overflow
}

func (o *Observer) removeOldest(expired bool) {
	if o.length == 0 {
		return
	}
	o.bytes -= o.events[o.head].bytes
	o.events[o.head] = retainedEvent{}
	o.head = (o.head + 1) % len(o.events)
	o.length--
	if expired {
		o.coverage.Expired++
	} else {
		o.coverage.Evicted++
	}
}

func importantEvent(e Event) bool {
	return e.Outcome == OutcomeError || e.Outcome == OutcomeTimeout || e.Outcome == OutcomeRejected || e.Outcome == OutcomeDiscarded || e.Reason == ReasonPanic
}

func (o *Observer) removeError(expired bool) {
	r := &o.errors
	if r.length == 0 {
		return
	}
	r.bytes -= r.events[r.head].bytes
	r.events[r.head] = retainedEvent{}
	r.head = (r.head + 1) % len(r.events)
	r.length--
	if expired {
		o.coverage.Expired++
	} else {
		o.coverage.Evicted++
	}
}

func (o *Observer) expire(now time.Time) {
	for o.length > 0 && now.Sub(o.events[o.head].retainedAt) > o.options.TTL {
		o.removeOldest(true)
	}
	for o.errors.length > 0 && now.Sub(o.errors.events[o.errors.head].retainedAt) > o.options.TTL {
		o.removeError(true)
	}
	if now.Before(o.nextMapExpiry) {
		return
	}
	interval := min(o.options.TTL/4, time.Second)
	o.nextMapExpiry = now.Add(interval)
	for {
		id, s, exists := o.oldestRequest()
		if !exists || now.Sub(s.UpdatedAt) <= o.options.TTL {
			break
		}
		delete(o.requests, id)
		o.requestOldest++
		o.rememberMissing(o.missingRequests, &o.missingRequestOrder, id, Stale, now, o.options.MaxRequests)
	}
	// 只维护已停止实例的独立队列，空闲的运行中 Actor 不参与过期遍历。
	for position := o.stoppedOrder.Front(); position != nil; {
		next := position.Next()
		id := position.Value.(*identityEntry).id
		if s, ok := o.actors[id]; ok && now.Sub(s.UpdatedAt) > o.options.TTL {
			o.removeActor(id)
			o.rememberMissing(o.missingActors, &o.missingActorOrder, id, Stale, now, o.options.MaxActors)
		}
		position = next
	}
}

func (o *Observer) rememberMissing(table map[string]missing, order *list.List, id string, state Availability, now time.Time, limit int) {
	position := table[id].position
	if position != nil {
		order.MoveToBack(position)
	} else if len(table) >= limit {
		position = order.Front()
		delete(table, position.Value.(*identityEntry).id)
		position.Value.(*identityEntry).id = id
		order.MoveToBack(position)
	} else {
		position = order.PushBack(&identityEntry{id: id})
	}
	table[id] = missing{state: state, at: now, position: position}
}

func forgetMissing(table map[string]missing, order *list.List, id string) {
	if current, exists := table[id]; exists {
		order.Remove(current.position)
		delete(table, id)
	}
}

func (o *Observer) updateRequest(e Event, availability Availability, now time.Time) {
	if e.RequestID == "" {
		return
	}
	s, exists := o.requests[e.RequestID]
	if !exists {
		if len(o.requests) >= o.options.MaxRequests {
			id, _, _ := o.oldestRequest()
			if sequence := o.requests[id].LastSequence; sequence > o.requestEvictedThrough {
				o.requestEvictedThrough = sequence
			}
			delete(o.requests, id)
			o.requestOldest++
			o.rememberMissing(o.missingRequests, &o.missingRequestOrder, id, Evicted, now, o.options.MaxRequests)
			o.coverage.RequestEvicted++
		}
		s = RequestSnapshot{RequestID: e.RequestID, Context: e.Context, FirstAt: e.At}
	}
	// 调用方终结后仍可记录迟到阶段，但不能把 timeout 重写成处理成功。
	if !s.Terminal {
		s.Phase, s.Outcome, s.Reason, s.Terminal = e.Phase, e.Outcome, e.Reason, e.Terminal
	}
	s.UpdatedAt, s.LastSequence, s.Availability = now, e.Sequence, availability
	if availability == Available {
		s.ActorID, s.ActorPath, s.MessageType = e.ActorID, e.ActorPath, e.MessageType
	}
	o.requests[e.RequestID] = s
	o.appendRequestIndex(s)
	forgetMissing(o.missingRequests, &o.missingRequestOrder, e.RequestID)
}

// UpdateActor 全量替换该实例的已发布状态，不访问 Actor 对象。新实例需使用新 InstanceID。
func (o *Observer) UpdateActor(s ActorSnapshot) {
	if !o.Enabled() || o.options.Mode < Diagnostics || s.InstanceID == "" {
		return
	}
	if !validActorIdentity(s) {
		o.mu.Lock()
		if !o.closed.Load() {
			o.coverage.Dropped++
		}
		o.mu.Unlock()
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed.Load() {
		return
	}
	now := time.Now()
	s.SystemID = o.id
	s.InstanceID, s.Path, s.Type = o.retainTextLocked(s.InstanceID), o.retainTextLocked(s.Path), o.textLocked(s.Type)
	s.Lifecycle, s.Stage = o.textLocked(s.Lifecycle), o.textLocked(s.Stage)
	s.CurrentMessage, s.CurrentRequestID = o.textLocked(s.CurrentMessage), o.retainTextLocked(s.CurrentRequestID)
	s.VirtualKind, s.VirtualName = o.textLocked(s.VirtualKind), o.textLocked(s.VirtualName)
	s.Reason = validReason(s.Reason)
	for i := 0; i < int(s.ErrorCount); i++ {
		s.RecentErrors[i].RequestID = o.retainTextLocked(s.RecentErrors[i].RequestID)
		s.RecentErrors[i].MessageID = o.retainTextLocked(s.RecentErrors[i].MessageID)
		s.RecentErrors[i].Kind = validKind(s.RecentErrors[i].Kind)
		s.RecentErrors[i].Phase = validPhase(s.RecentErrors[i].Phase)
		s.RecentErrors[i].Outcome = validOutcome(s.RecentErrors[i].Outcome)
		s.RecentErrors[i].Reason = validReason(s.RecentErrors[i].Reason)
	}
	for i := int(s.ErrorCount); i < MaxActorErrors; i++ {
		s.RecentErrors[i] = ErrorFact{}
	}
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = now
	}
	o.expire(now)
	position := o.actorPositions[s.InstanceID]
	if position == nil && len(o.actors) >= o.options.MaxActors {
		position = o.actorOrder.Front()
		id := position.Value.(*identityEntry).id
		delete(o.actors, id)
		delete(o.actorPositions, id)
		if stopped := o.stoppedPositions[id]; stopped != nil {
			o.stoppedOrder.Remove(stopped)
			delete(o.stoppedPositions, id)
		}
		position.Value.(*identityEntry).id = s.InstanceID
		o.rememberMissing(o.missingActors, &o.missingActorOrder, id, Evicted, now, o.options.MaxActors)
		o.coverage.ActorEvicted++
	}
	if position == nil {
		position = o.actorOrder.PushBack(&identityEntry{id: s.InstanceID})
	} else {
		o.actorOrder.MoveToBack(position)
	}
	o.actorPositions[s.InstanceID] = position
	if s.Lifecycle == "stopped" || s.Lifecycle == "killed" {
		if stopped := o.stoppedPositions[s.InstanceID]; stopped != nil {
			o.stoppedOrder.MoveToBack(stopped)
		} else {
			o.stoppedPositions[s.InstanceID] = o.stoppedOrder.PushBack(&identityEntry{id: s.InstanceID})
		}
	} else if stopped := o.stoppedPositions[s.InstanceID]; stopped != nil {
		o.stoppedOrder.Remove(stopped)
		delete(o.stoppedPositions, s.InstanceID)
	}
	o.actors[s.InstanceID] = s
	forgetMissing(o.missingActors, &o.missingActorOrder, s.InstanceID)
}

func (o *Observer) removeActor(id string) {
	delete(o.actors, id)
	if position := o.actorPositions[id]; position != nil {
		o.actorOrder.Remove(position)
		delete(o.actorPositions, id)
	}
	if position := o.stoppedPositions[id]; position != nil {
		o.stoppedOrder.Remove(position)
		delete(o.stoppedPositions, id)
	}
}

func validKind(k Kind) Kind {
	switch k {
	case KindMessage, KindRequest, KindActor, KindAsync, KindScheduler, KindRemoting, KindVirtual, KindStore, KindDelivery, KindTopic, KindSystem, KindRouter, KindService:
		return k
	}
	return KindSystem
}
func validPhase(p Phase) Phase {
	switch p {
	case PhaseSend, PhaseRoute, PhaseActivate, PhaseAdmission, PhaseEnqueue, PhaseStart, PhaseReturn, PhaseReply, PhaseComplete, PhaseTimeout, PhaseCancel, PhaseReject, PhaseDiscard, PhaseAsyncWait, PhaseAsyncReady, PhaseAsyncResume, PhaseSchedule, PhaseTrigger, PhaseEncode, PhaseWrite, PhaseReceive, PhaseRestore, PhaseOwnership, PhaseStateSave, PhaseConsensus, PhasePersist, PhaseCommit, PhaseSpawn, PhaseRestart, PhaseStop, PhasePause, PhaseResume:
		return p
	}
	return Phase("other")
}
func validOutcome(v Outcome) Outcome {
	switch v {
	case OutcomePending, OutcomeOK, OutcomeError, OutcomeUnknown, OutcomeRejected, OutcomeCancelled, OutcomeTimeout, OutcomeDiscarded, OutcomeLate, OutcomeUnhandled:
		return v
	}
	return OutcomeUnknown
}
func validReason(v Reason) Reason {
	switch v {
	case ReasonNone, ReasonOther, ReasonCapacity, ReasonStopped, ReasonTimeout, ReasonCancelled, ReasonUnavailable, ReasonNoRoute, ReasonOwnership, ReasonCodec, ReasonTransport, ReasonPanic, ReasonUnsupported, ReasonNotFound:
		return v
	}
	return ReasonOther
}
