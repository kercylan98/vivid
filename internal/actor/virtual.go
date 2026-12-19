package actor

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/internal/scheduler"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/kercylan98/vivid/pkg/ves"
)

type virtualKey struct {
	kind string
	name string
}

type virtualDelivery struct {
	trace                observability.TraceContext
	requestID, messageID string
	system               bool
	sender               vivid.ActorRef
	recipient            vivid.ActorRef
	message              vivid.Message
	request              *future.Future[vivid.Message] // Tell 不持有请求；已结束的排队 Ask 不再投递
}

type virtualActivation struct {
	observation  virtualObservation // 首次触发激活的值身份，后续排队请求不改写
	key          virtualKey
	registration vivid.VirtualActorRegistration
	mailbox      *virtualMailbox
	queue        []virtualDelivery
	creating     bool
	ownership    *virtualOwnershipState
	activating   []virtualRouteDelivery // 只等待初始化与归属复核，不持有业务消息
}

func newVirtualActivation(key virtualKey, registration vivid.VirtualActorRegistration) *virtualActivation {
	return &virtualActivation{key: key, registration: registration}
}

// provide 在首次构造与重启中共用失败边界，保留 panic(error) 的原始原因。
func (a *virtualActivation) provide() (actor vivid.Actor, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			actor = nil
			if cause, ok := failure.(error); ok {
				err = fmt.Errorf("virtual actor provider panicked: %w", cause)
			} else {
				err = fmt.Errorf("virtual actor provider panicked (%T)", failure)
			}
		}
	}()
	return a.registration.Provide(a.key.name)
}

// virtualCoordinator 只协调本系统的逻辑身份与物理实例，不保存业务 ActorContext 供外部调用。
// 锁内只更新登记和默认邮箱，Provider、生命周期及失败回调均在锁外执行。
type virtualCoordinator struct {
	system       *System
	options      vivid.VirtualActorOptions
	mu           sync.Mutex
	entries      map[virtualKey]*virtualActivation
	waiting      []*virtualActivation
	running      int
	pending      int
	closed       bool
	drain        *virtualDrain // 仅显式排空时创建；不影响发送端路由与协调节点
	gate         *virtualOwnershipGate
	cluster      *virtualCluster // 集群环境的发送端，与本地归属准入共用生命周期
	clusterError error           // 构造期配置错误，由 Start 返回
	retiring     []*virtualActivation
	checking     []*virtualRouteBatch
	ingress      virtualIngressMailbox
	activateNext bool // 复核与激活交替取得空闲槽，持续远程流量不能饿死首次激活
}

func newVirtualCoordinator(system *System) *virtualCoordinator {
	options := system.options.VirtualActorOptions
	if options.IdleTimeout == 0 {
		options.IdleTimeout = 10 * time.Minute
	}
	if options.ActivationConcurrency == 0 {
		options.ActivationConcurrency = 16
	}
	if options.PendingMessageLimit == 0 {
		options.PendingMessageLimit = 4096
	}
	if options.ActivationLimit == 0 {
		options.ActivationLimit = 65536
	}
	v := &virtualCoordinator{system: system, options: options, entries: make(map[virtualKey]*virtualActivation)}
	v.ingress.coordinator = v
	return v
}

func (s *System) dispatchVirtual(system bool, sender, recipient vivid.ActorRef, message vivid.Message, request *future.Future[vivid.Message]) error {
	return s.dispatchVirtualObserved(system, sender, recipient, message, request, observability.TraceContext{}, "", "")
}

func (s *System) dispatchVirtualObserved(system bool, sender, recipient vivid.ActorRef, message vivid.Message, request *future.Future[vivid.Message], trace observability.TraceContext, requestID, messageID string) error {
	if s.virtualCoordinator == nil {
		return vivid.ErrorVirtualActorProviderNotFound
	}
	if s.options.ClusterOptions != nil {
		identity, ok := recipient.(virtual.Identity)
		if !ok || identity == nil {
			return vivid.ErrorIllegalArgument
		}
		coordinator := s.virtualCoordinatorFor(identity.Kind(), identity.Name())
		if coordinator.cluster == nil {
			return vivid.ErrorVirtualRouteUnavailable.With(vivid.ErrorCoordinationNotEnabled)
		}
		return coordinator.dispatchCluster(virtualDelivery{system: system, sender: sender, recipient: recipient, message: message, request: request, trace: trace, requestID: requestID, messageID: messageID})
	}
	return s.virtualCoordinator.dispatch(virtualDelivery{system: system, sender: sender, recipient: recipient, message: message, request: request, trace: trace, requestID: requestID, messageID: messageID})
}

func (v *virtualCoordinator) dispatch(delivery virtualDelivery) error {
	identity, ok := delivery.recipient.(virtual.Identity)
	if !ok || identity == nil {
		return vivid.ErrorVirtualRecipientException
	}
	key := virtualKey{kind: identity.Kind(), name: identity.Name()}
	if key.kind == "" || key.name == "" {
		return vivid.ErrorIllegalArgument.WithMessage("virtual actor kind and name are required")
	}
	registration := v.system.options.VirtualActors[key.kind]
	if registration == nil {
		return vivid.ErrorVirtualActorProviderNotFound.WithMessage(key.kind)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return vivid.ErrorActorSystemStopped
	}
	if v.drain != nil {
		return vivid.ErrorVirtualActorsDraining
	}
	if v.gate != nil && v.ownerSessionFenced() {
		return vivid.ErrorVirtualOwnershipConflict
	}
	if delivery.request != nil && delivery.request.IsCompleted() {
		return nil
	}
	entry := v.entries[key]
	if entry != nil && !entry.creating && entry.mailbox != nil && !entry.mailbox.closing {
		return entry.mailbox.deliverLocked(delivery)
	}
	if v.pending >= v.options.PendingMessageLimit {
		return vivid.ErrorVirtualPendingMessagesFull
	}
	if entry == nil {
		if len(v.entries) >= v.options.ActivationLimit {
			return vivid.ErrorVirtualActivationLimitReached
		}
		entry = newVirtualActivation(key, registration)
		entry.observation = virtualObservation{delivery.trace, delivery.requestID, delivery.messageID}
		v.entries[key] = entry
		v.waiting = append(v.waiting, entry)
	}
	v.retryOwnershipLocked(entry)
	entry.queue = append(entry.queue, delivery)
	v.pending++
	v.startLocked()
	return nil
}

func (v *virtualCoordinator) startLocked() {
	for v.running < v.options.ActivationConcurrency {
		if len(v.retiring) > 0 {
			entry := v.retiring[0]
			v.retiring[0] = nil
			v.retiring = v.retiring[1:]
			v.running++
			go v.releaseOwnership(entry)
			continue
		}
		if len(v.checking) > 0 && (v.closed || !v.activateNext || len(v.waiting) == 0) {
			batch := v.checking[0]
			v.checking[0] = nil
			v.checking = v.checking[1:]
			batch.deliveries, batch.state.deliveries = batch.state.deliveries, nil
			v.running++
			v.activateNext = true
			go v.checkRoute(batch)
			continue
		}
		if v.closed || len(v.waiting) == 0 {
			return
		}
		parent, err := v.system.beginActorCreation()
		if err != nil {
			// Stop 关闭创建准入后会清空尚未开始的等待，不在锁内结束 Future。
			return
		}
		entry := v.waiting[0]
		v.waiting[0] = nil
		v.waiting = v.waiting[1:]
		entry.creating = true
		v.activateNext = false
		v.running++
		go v.create(parent, entry)
	}
}

func (v *virtualCoordinator) create(parent *Context, entry *virtualActivation) {
	var err error
	started := virtualObservationStart(v.system.observer)
	defer func() {
		if fault := recover(); fault != nil {
			err = vivid.ErrorActorSpawnFailed.With(fmt.Errorf("virtual actor initialization panic: %v", fault))
		}
		v.complete(entry, err)
		if !started.IsZero() {
			recordVirtualObservation(v.system.observer, virtualObservationContext(v.system.options.Context, entry.observation), started, observability.PhaseActivate, "virtual.create", 0, err)
		}
	}()
	if v.gate != nil {
		if err = v.claimOwnership(entry); err != nil {
			return
		}
	}
	actor, err := entry.provide()
	if err != nil {
		err = vivid.ErrorActorSpawnFailed.With(err)
		return
	}
	if actor == nil {
		err = vivid.ErrorActorSpawnFailed.WithMessage("virtual actor provider returned nil")
		return
	}
	value := reflect.ValueOf(actor)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if value.IsNil() {
			err = vivid.ErrorActorSpawnFailed.WithMessage("virtual actor provider returned nil")
			return
		}
	}
	state, err := v.restoreVirtualState(entry, actor)
	if err != nil {
		return
	}
	_, err = parent.actorOf(actor, func(initializer *contextInitializer) {
		initializer.beforeMailbox = func() error {
			if initializer.ctx.options.Mailbox != nil {
				return vivid.ErrorIllegalArgument.WithMessage("virtual actors require the framework mailbox; use MailboxCapacity to bound it")
			}
			if v.gate != nil {
				return v.validateOwnership(entry)
			}
			return nil
		}
		// 业务固定选项仍生效；物理名称由激活管理，重启直接使用逻辑身份绑定的虚拟工厂。
		initializer.options = append(initializer.options,
			vivid.WithActorName(fmt.Sprintf("@virtual-%d", actorIncrementId.Add(1))),
		)
		initializer.mailboxFactory = func(ctx *Context) vivid.Mailbox {
			m := &virtualMailbox{coordinator: v, entry: entry, ctx: ctx, state: state, lastActivity: time.Now()}
			if entry.ownership != nil {
				m.generation = entry.ownership.value.Generation
			}
			m.Mailbox = ctx.defaultMailbox(m)
			v.mu.Lock()
			m.closing = v.drain != nil
			entry.mailbox = m
			v.mu.Unlock()
			return m
		}
	})
}

func (v *virtualCoordinator) complete(entry *virtualActivation, err error) {
	var stopping *virtualMailbox
	var overloaded []virtualDelivery
	releasing := false
	defer func() {
		if !releasing {
			v.system.actorCreations.Done()
		}
		v.finishDrain()
	}()
	v.mu.Lock()
	v.running--
	entry.creating = false
	queued := entry.queue
	entry.queue = nil
	activating := entry.activating
	entry.activating = nil
	v.pending -= len(queued)
	if v.closed {
		err = vivid.ErrorActorSystemStopped
	}
	if err == nil && (entry.mailbox == nil || entry.mailbox.released) {
		err = vivid.ErrorActorDeaded
	}
	if err == nil {
		v.startRebalanceLocked(entry)
		if len(activating) > 0 {
			v.queueRouteLocked(entry, activating...)
		}
		for _, delivery := range queued {
			if delivery.request == nil || !delivery.request.IsCompleted() {
				if err := entry.mailbox.deliverLocked(delivery); err != nil {
					overloaded = append(overloaded, delivery)
				}
			}
		}
		if v.drain != nil {
			entry.mailbox.drainLocked()
		}
	} else {
		v.failDrainLocked(err)
		v.pending -= len(activating)
		if entry.ownership != nil {
			if entry.ownership.recovering {
				// 未知领取或已完成旧实例清理，仅保留证据等待下一条独立请求。
				entry.ownership.retiring = false
				if v.closed || v.drain != nil {
					delete(v.entries, entry.key)
				}
			} else if entry.mailbox != nil && !entry.mailbox.released {
				entry.mailbox.closing = true
				stopping = entry.mailbox
			} else {
				// 无存活子 Actor 时，创建等待仍需覆盖归属释放，保留本系统的控制入口。
				after := entry.ownership.after
				entry.ownership.after = func() {
					defer v.system.actorCreations.Done()
					if after != nil {
						after()
					}
				}
				releasing = true
				v.retireLocked(entry)
			}
		} else {
			delete(v.entries, entry.key)
		}
	}
	v.startLocked()
	v.finishOwnershipLocked()
	v.mu.Unlock()
	for _, delivery := range overloaded {
		v.fail(delivery, vivid.ErrorMailboxOverloaded)
	}
	if stopping != nil {
		v.system.Kill(stopping.ctx.ref, false, "virtual activation did not complete")
	}
	if err != nil {
		status := virtual.ActivationFailed
		if errors.Is(err, vivid.ErrorActorSystemStopped) {
			status = virtual.ActivationStopped
		} else if errors.Is(err, clusterstore.ErrRaftOutcomeUnknown) {
			status = virtual.ActivationUnknown
		} else if errors.Is(err, clusterstore.ErrVirtualOwnershipConflict) {
			status = virtual.ActivationConflict
		}
		for _, delivery := range activating {
			v.replyActivation(delivery, status, 0)
		}
		for _, delivery := range queued {
			v.fail(delivery, err)
		}
	}
}

func (v *virtualCoordinator) fail(delivery virtualDelivery, err error) {
	if delivery.request != nil {
		delivery.request.Close(err)
		return
	}
	v.system.Logger().Error("virtual actor delivery failed", log.Any("recipient", delivery.recipient), log.Any("error", err))
	v.system.TellSelf(ves.DeathLetterEvent{Envelope: mailbox.NewEnvelop(delivery.system, delivery.sender, delivery.recipient, delivery.message), Time: time.Now()})
}

func (v *virtualCoordinator) close() {
	v.mu.Lock()
	v.closed = true
	if v.drain != nil && !v.drain.finished {
		v.drain.err = vivid.ErrorActorSystemStopped.With(v.drain.err)
		v.drain.finished = true
		close(v.drain.done)
	}
	if v.gate != nil {
		v.gate.deadline = time.Now().Add(v.gate.timeout)
	}
	var queued []virtualDelivery
	var activating []virtualRouteDelivery
	for key, entry := range v.entries {
		activating = append(activating, entry.activating...)
		v.pending -= len(entry.activating)
		entry.activating = nil
		queued = append(queued, entry.queue...)
		v.pending -= len(entry.queue)
		entry.queue = nil
		if !entry.creating && entry.mailbox == nil && (entry.ownership == nil || entry.ownership.recovering) {
			delete(v.entries, key)
		}
	}
	v.waiting = nil
	v.startLocked()
	v.finishOwnershipLocked()
	v.mu.Unlock()
	if v.cluster != nil {
		v.cluster.cancel()
	}
	if v.gate != nil {
		v.gate.cancel()
	}
	for _, delivery := range queued {
		v.fail(delivery, vivid.ErrorActorSystemStopped)
	}
	for _, delivery := range activating {
		v.replyActivation(delivery, virtual.ActivationStopped, 0)
	}
}

type virtualIdleCheck struct{ marker byte }

// virtualMailbox 保留原始信封和业务 Actor，仅在虚拟实例上增加空闲观察与投递准入。
// 协调器锁保护入队、待处理计数和钝化切换；业务执行不持有该锁。
type virtualMailbox struct {
	vivid.Mailbox
	coordinator  *virtualCoordinator
	entry        *virtualActivation
	ctx          *Context
	state        *virtualState               // 仅由邮箱消费者切换；保存句柄绑定当前实例
	generation   uint64                      // 构造期固定，释放或复用激活登记不得改变已发布的代次
	validation   *virtualExecutionValidation // 仅缓存固定条件的编码，不缓存多数派确认。
	pending      int
	lastActivity time.Time
	closing      bool
	released     bool
	fenced       bool // 确认失权后永久拒绝业务，与正常排空的 closing 分开
	timer        *scheduler.Timer
	check        *virtualIdleCheck
}

func (c *Context) VirtualActivation() (vivid.VirtualActorActivation, bool) {
	m, ok := c.mailbox.(*virtualMailbox)
	if !ok {
		return vivid.VirtualActorActivation{}, false
	}
	activation := vivid.VirtualActorActivation{Kind: m.entry.key.kind, Name: m.entry.key.name, Generation: m.generation}
	if m.generation != 0 && c.system.options.ClusterOptions != nil {
		activation.ClusterName = c.system.options.ClusterOptions.Name
		activation.Group = m.coordinator.gate.group
	}
	return activation, true
}

func (m *virtualMailbox) deliverLocked(delivery virtualDelivery) error {
	var e vivid.Envelop = mailbox.NewEnvelop(delivery.system, delivery.sender, m.ctx.ref, delivery.message)
	if m.ctx.observation != nil {
		e = &observedEnvelop{Envelop: e, trace: delivery.trace, requestID: delivery.requestID, messageID: delivery.messageID}
	}
	return m.enqueueLocked(e)
}
func (m *virtualMailbox) enqueueLocked(envelope vivid.Envelop) error {
	counted := !envelope.System()
	if counted {
		m.pending++
		m.lastActivity = time.Now()
	}
	if admission, ok := m.Mailbox.(vivid.AdmissionMailbox); ok {
		if err := admission.TryEnqueue(envelope); err != nil {
			if counted {
				m.pending--
			}
			return err
		}
	} else {
		m.Mailbox.Enqueue(envelope)
	}
	return nil
}
func (m *virtualMailbox) TryEnqueue(envelope vivid.Envelop) error {
	_, observed := envelope.(observationCarrier)
	if _, ok := envelope.(*mailbox.Envelop); !ok && !observed && !mailbox.IsContinuation(envelope) && !mailbox.IsReceived(envelope) {
		envelope = mailbox.NewEnvelop(envelope.System(), envelope.Sender(), envelope.Receiver(), envelope.Message())
	}
	v := m.coordinator
	v.mu.Lock()
	defer v.mu.Unlock()
	if m.closing && !envelope.System() {
		return vivid.ErrorActorDeaded
	}
	return m.enqueueLocked(envelope)
}
func (m *virtualMailbox) Enqueue(envelope vivid.Envelop) {
	if err := m.TryEnqueue(envelope); err != nil {
		m.ctx.rejectMailboxWith(envelope, err)
	}
}

func (m *virtualMailbox) HandleEnvelop(envelope vivid.Envelop) {
	if mailbox.IsReceived(envelope) {
		defer mailbox.ReleaseReceived(envelope)
	}
	if check, ok := envelope.Message().(*virtualMove); ok {
		m.prepareMove(check)
		return
	}
	if check, ok := envelope.Message().(*virtualIdleCheck); ok {
		m.onIdle(check)
		return
	}
	if _, killing := envelope.Message().(*vivid.OnKill); killing {
		// 显式终止也在执行用户收尾前关闭逻辑投递，原地重启由 Context 内部推进。
		m.coordinator.mu.Lock()
		m.closing = true
		m.coordinator.mu.Unlock()
	}
	if m.generation == 0 || m.allowExecution(envelope) {
		if _, launch := envelope.Message().(*vivid.OnLaunch); launch {
			m.state.setActive(true)
		}
		m.ctx.HandleEnvelop(envelope)
		if m.state != nil && m.state.invalid.Load() {
			v := m.coordinator
			v.mu.Lock()
			stop := !m.fenced && !m.released
			m.fenced, m.closing = true, true
			v.mu.Unlock()
			if stop {
				v.system.Kill(m.ctx.ref, false, "virtual actor state unavailable")
			}
		}
	} else if completion, ok := envelope.Message().(*asyncCompletion); ok {
		completion.entry.abandon(vivid.ErrorVirtualRouteUnavailable)
	}
	v := m.coordinator
	v.mu.Lock()
	if !envelope.System() {
		m.pending--
		m.lastActivity = time.Now()
	}
	if _, launch := envelope.Message().(*vivid.OnLaunch); launch && !m.closing && !v.closed {
		m.scheduleLocked(v.options.IdleTimeout)
	}
	v.mu.Unlock()
}

func (m *virtualMailbox) scheduleLocked(delay time.Duration) {
	if m.timer != nil {
		m.timer.Stop()
	}
	if delay <= 0 {
		return
	}
	check := new(virtualIdleCheck)
	m.check = check
	m.timer = m.coordinator.system.timers.AfterFunc(delay, func() {
		// 系统队列保证暂停普通邮箱时仍能检查；不经过用户调度登记。
		m.Mailbox.Enqueue(mailbox.NewEnvelop(true, m.ctx.ref, m.ctx.ref, check))
	})
}

func (m *virtualMailbox) onIdle(check *virtualIdleCheck) {
	v := m.coordinator
	v.mu.Lock()
	if check != m.check || m.closing || v.closed {
		v.mu.Unlock()
		return
	}
	remaining := v.options.IdleTimeout - time.Since(m.lastActivity)
	if remaining > 0 || m.pending > 0 || m.ctx.asyncBusy() || m.ctx.StashCount() > 0 || atomic.LoadInt32(&m.ctx.state) != running {
		if remaining <= 0 {
			remaining = v.options.IdleTimeout
		}
		m.scheduleLocked(remaining)
		v.mu.Unlock()
		return
	}
	// 与所有入队共用准入边界；后续逻辑投递等待本实例最终清理，物理引用不迁移。
	m.closing = true
	v.mu.Unlock()
	m.ctx.Kill(m.ctx.ref, false, "virtual actor idle")
}

func (m *virtualMailbox) release() {
	m.releaseThen(nil)
}

func (m *virtualMailbox) releaseThen(after func()) {
	m.state.setActive(false)
	v := m.coordinator
	defer v.finishDrain()
	v.mu.Lock()
	if m.released {
		v.mu.Unlock()
		return
	}
	m.closing, m.released = true, true
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.check = nil
	if v.entries[m.entry.key] != m.entry || m.entry.mailbox != m {
		v.mu.Unlock()
		if after != nil {
			after()
		}
		return
	}
	if m.entry.ownership != nil {
		m.entry.ownership.after = after
		if !m.entry.creating {
			v.retireLocked(m.entry)
			v.startLocked()
		}
		v.mu.Unlock()
		return
	}
	if m.entry.creating {
		v.mu.Unlock()
		if after != nil {
			after()
		}
		return
	}
	m.entry.mailbox = nil
	if len(m.entry.queue) > 0 && !v.closed {
		v.waiting = append(v.waiting, m.entry)
		v.startLocked()
	} else {
		delete(v.entries, m.entry.key)
	}
	v.mu.Unlock()
	if after != nil {
		after()
	}
}

func (m *virtualMailbox) SetAsyncSuspended(suspended bool) {
	m.Mailbox.(interface{ SetAsyncSuspended(bool) }).SetAsyncSuspended(suspended)
}
