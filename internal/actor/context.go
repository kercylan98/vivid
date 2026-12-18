package actor

import (
	"fmt"
	"reflect"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/chain"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/internal/messages"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/kercylan98/vivid/pkg/ves"
)

var (
	_ vivid.ActorContext   = (*Context)(nil)
	_ vivid.EnvelopHandler = (*Context)(nil)
)

var (
	actorIncrementId atomic.Uint64
)

const (
	running int32 = iota
	killing
	killed
)

func NewContext(system *System, parent vivid.ActorRef, actor vivid.Actor, options ...vivid.ActorOption) (*Context, error) {
	return newContext(system, parent, actor, nil, options...)
}

func newContext(system *System, parent vivid.ActorRef, actor vivid.Actor, configure func(*contextInitializer), options ...vivid.ActorOption) (*Context, error) {
	ctx := &Context{
		options: &vivid.ActorOptions{
			DefaultAskTimeout: system.options.DefaultAskTimeout, // 默认继承系统默认的 Ask 超时时间
			Logger:            system.options.Logger,            // 默认继承系统默认的日志记录器
		},
		system:        system,
		parent:        parent,
		behaviorStack: NewBehaviorStack(),
		launchTime:    time.Now(),
	}
	ctx.scheduler.Store(newScheduler(ctx))
	initialized := false
	defer func() {
		if !initialized {
			ctx.rollbackInitialization()
		}
	}()

	initializer := newContextInitializer(ctx, actor, initContextOptions(ctx, actor, options)...)
	if configure != nil {
		configure(initializer)
	}

	if err := chain.New().
		Append(chain.ChainFN(initializer.applyOptions)).
		Append(chain.ChainFN(initializer.initActor)).
		Append(chain.ChainFN(initializer.initRef)).
		Append(chain.ChainFN(initializer.prelaunch)).
		Append(chain.ChainFN(initializer.initMailbox)).
		Append(chain.ChainFN(initializer.initBehavior)).
		Run(); err != nil {
		return nil, vivid.ErrorActorSpawnFailed.With(err)
	}
	initialized = true
	return ctx, nil
}

func initContextOptions(ctx *Context, actor vivid.Actor, userOptions []vivid.ActorOption) []vivid.ActorOption {
	if fixedOptionActor, ok := actor.(vivid.FixedOptionActor); ok {
		userOptions = append(userOptions, fixedOptionActor.FixedOptions(ctx)...)
	}
	var newUserOptions []vivid.ActorOption
	for _, option := range userOptions {
		if option == nil {
			continue
		}
		newUserOptions = append(newUserOptions, option)
	}
	return newUserOptions
}

type Context struct {
	asyncState    atomic.Pointer[actorAsync]
	options       *vivid.ActorOptions                // 当前 ActorContext 的选项
	system        *System                            // 当前 ActorContext 所属的 ActorSystem
	parent        vivid.ActorRef                     // 父 Actor 引用，如果为 nil 则表示根 Actor
	ref           vivid.ActorRef                     // 当前 Actor 引用
	actor         vivid.Actor                        // 当前 Actor
	behaviorStack *BehaviorStack                     // 行为栈
	mailbox       vivid.Mailbox                      // 邮箱
	children      map[vivid.ActorPath]vivid.ActorRef // 懒加载的子 Actor 引用
	envelop       vivid.Envelop                      // 当前 ActorContext 的消息
	launchTime    time.Time                          // Actor 启动时间
	state         int32                              // 状态
	zombie        bool                               // 是否为僵尸状态
	restarting    *RestartMessage                    // 正在重启的消息
	watchers      map[string]vivid.ActorRef          // 正在监听该 Actor 终止事件的 ActorRef，其中 key 为 ActorRef 的完整路径
	stash         []vivid.Envelop                    // 暂存区
	scheduler     atomic.Pointer[Scheduler]          // 当前生命周期的调度器
	phaseKill     *phaseKill                         // 多阶段终止流程
	requestEpoch  atomic.Uint64                      // 请求生命周期，奇数表示收尾结束，登记与切换由 futureLock 协调
	observation   *actorObservation                  // 可选观测状态放在末尾，保持原有热字段布局
}

func (c *Context) WithPhaseKill(completed <-chan struct{}, timeout time.Duration, behavior vivid.Behavior) error {
	if completed == nil {
		return vivid.ErrorIllegalArgument.WithMessage("completed channel is required")
	}
	if timeout <= 0 {
		return vivid.ErrorIllegalArgument.WithMessage("timeout is required and must be greater than 0")
	}
	if behavior == nil {
		return vivid.ErrorIllegalArgument.WithMessage("behavior is required")
	}
	c.phaseKill = newPhaseKill(completed, timeout, behavior)
	return nil
}

func (c *Context) Stash() {
	if c.observation != nil {
		c.stash = append(c.stash, compactObservationEnvelop(c.envelop))
		return
	}
	c.stash = append(c.stash, c.envelop)
}

func (c *Context) Unstash(num ...int) {
	stashCount := len(c.stash)
	if stashCount == 0 {
		return
	}

	// 快速通道
	if len(num) == 0 {
		c.mailbox.Enqueue(c.stash[0])
		c.stash = c.stash[1:]
		return
	}

	// 批量恢复
	popCount := num[0]
	if popCount <= 0 || popCount > stashCount {
		popCount = stashCount
	}

	for i := 0; i < popCount; i++ {
		c.mailbox.Enqueue(c.stash[i])
	}
	c.stash = c.stash[popCount:]

	// 如果全部恢复，则释放底层数组
	if stashCount == popCount {
		c.stash = nil
	}
}

func (c *Context) StashCount() int {
	return len(c.stash)
}

func (c *Context) Metrics() metrics.Metrics {
	return c.system.Metrics()
}

func (c *Context) IsMetricsEnabled() bool {
	return c.system.IsMetricsEnabled()
}

func (c *Context) Logger() log.Logger {
	return c.options.Logger
}

func (c *Context) System() vivid.ActorSystem {
	return c.system
}

func (c *Context) Parent() vivid.ActorRef {
	return c.parent
}

func (c *Context) Ref() vivid.ActorRef {
	return c.ref
}

func (c *Context) Mailbox() vivid.Mailbox {
	return c.mailbox
}

func (c *Context) Name() string {
	return c.options.Name
}

func (c *Context) EventStream() vivid.EventStream {
	return c.system.eventStream
}

func (c *Context) Scheduler() vivid.Scheduler {
	return c.scheduler.Load()
}

func (c *Context) ActorOf(actor vivid.Actor, options ...vivid.ActorOption) (vivid.ActorRef, error) {
	return c.actorOf(actor, nil, options...)
}

func (c *Context) actorOf(actor vivid.Actor, configure func(*contextInitializer), options ...vivid.ActorOption) (vivid.ActorRef, error) {
	var status = atomic.LoadInt32(&c.state)
	if status == killed {
		return nil, vivid.ErrorActorDeaded
	}

	childCtx, err := newContext(c.system, c.ref, actor, configure, options...)
	if err != nil {
		return nil, err
	}

	if c.system.appendActorContext(childCtx) {
		childCtx.rollbackInitialization()
		return nil, vivid.ErrorActorAlreadyExists.WithMessage(childCtx.Ref().GetPath())
	}

	c.addChild(childCtx.Ref())

	c.tell(true, childCtx.Ref(), new(vivid.OnLaunch))
	c.Logger().Debug("actor spawned", log.String("path", childCtx.Ref().GetPath()))

	// 通知事件流
	c.EventStream().Publish(c, ves.ActorSpawnedEvent{
		ActorRef: childCtx.Ref(),
		Type:     reflect.TypeOf(actor),
	})

	if status == killing {
		c.Kill(childCtx.ref, false, "parent killed")
	}
	return childCtx.Ref(), nil
}

func (c *Context) Sender() vivid.ActorRef {
	return c.envelop.Sender()
}

func (c *Context) Reply(message vivid.Message) {
	c.observeStage(observability.KindMessage, observability.PhaseReply, observability.OutcomeOK, observability.ReasonNone, 0)
	c.Tell(c.envelop.Sender(), message)
}

func (c *Context) TellSelf(message vivid.Message) {
	if c.observation != nil && !c.observation.metricsOnly {
		c.tell(false, c.ref, message)
		return
	}
	if c.observation != nil {
		c.recordMetricMessage(observability.PhaseSend)
	}
	if m, ok := c.mailbox.(*mailbox.UnboundedMailbox); ok {
		ref := c.ref.(*Ref)
		mailbox.EnqueueMessage(m, ref, ref, message)
		return
	}
	c.mailbox.Enqueue(mailbox.NewEnvelop(false, c.ref, c.ref, message))
}

func (c *Context) Tell(recipient vivid.ActorRef, message vivid.Message) {
	if c.observation != nil && !c.observation.metricsOnly && recipient != nil {
		c.tell(false, recipient, message)
		return
	}
	if recipient == nil {
		c.system.mailbox.Enqueue(mailbox.NewEnvelop(false, c.ref, recipient, message))
		return
	}
	// 已缓存的本地默认邮箱直接投递，远程及其他邮箱继续使用统一路由
	sender := c.ref.(*Ref)
	if ref, ok := recipient.(*Ref); ok && ref.address == sender.address {
		if cached := ref.cache.Load(); cached != nil {
			if m := cached.local; m != nil {
				if _, ok := message.(*vivid.OnKill); !ok {
					if c.observation != nil {
						c.recordMetricMessage(observability.PhaseSend)
					}
					mailbox.EnqueueMessage(m, sender, ref, message)
					return
				}
			}
		}
	}
	if recipient.Equals(c.ref) {
		c.TellSelf(message)
		return
	}
	c.tell(false, recipient, message)
}

func (c *Context) tell(system bool, recipient vivid.ActorRef, message vivid.Message) {
	if err := c.tellWithSender(system, c.ref, recipient, message); err != nil {
		// 本地消息直接投递，不经过虚拟协调器，不返回错误
		// 意外情况记录日志用于排查
		c.Logger().Error("failed to tell", log.String("path", c.ref.GetPath()), log.String("recipient", recipient.GetPath()), log.Any("message", message), log.Any("error", err))
	}
}

func (c *Context) enqueueToMailbox(recipient vivid.ActorRef, envelop vivid.Envelop) {
	// 提前标记目标 Actor 是否即将被关闭
	if _, ok := envelop.Message().(*vivid.OnKill); ok {
		c.system.markActorAsClosing(recipient)
	}

	receiverMailbox := c.system.findMailbox(recipient.(*Ref))
	receiverMailbox.Enqueue(envelop)
}

func (c *Context) tellWithSender(system bool, sender vivid.ActorRef, recipient vivid.ActorRef, message vivid.Message) (err error) {
	if c.observation != nil && !c.observation.metricsOnly {
		trace, requestID, messageID := c.observationMetadata()
		return c.tellObserved(system, sender, recipient, message, trace, requestID, messageID)
	}
	if c.observation != nil {
		c.recordMetricMessage(observability.PhaseSend)
	}
	if !recipient.IsVirtual() {
		if _, ok := message.(*vivid.OnKill); ok {
			c.system.markActorAsClosing(recipient)
		}
		receiverMailbox := c.system.findMailbox(recipient.(*Ref))
		if !system {
			if m, ok := receiverMailbox.(*mailbox.UnboundedMailbox); ok {
				if senderRef, ok := sender.(*Ref); ok {
					mailbox.EnqueueMessage(m, senderRef, recipient.(*Ref), message)
					return
				}
			}
		}
		receiverMailbox.Enqueue(mailbox.NewEnvelop(system, sender, recipient, message))
	} else {
		err = c.system.dispatchVirtual(system, sender, recipient, message, nil)
	}
	return
}

func (c *Context) Ask(recipient vivid.ActorRef, message vivid.Message, timeout ...time.Duration) vivid.Future[vivid.Message] {
	return c.ask(false, recipient, message, timeout...)
}

func (c *Context) ask(system bool, recipient vivid.ActorRef, message vivid.Message, timeout ...time.Duration) vivid.Future[vivid.Message] {
	return c.askWithSender(system, c.ref, recipient, message, timeout...)
}

func (c *Context) askWithSender(system bool, sender vivid.ActorRef, recipient vivid.ActorRef, message vivid.Message, timeout ...time.Duration) vivid.Future[vivid.Message] {
	return c.askWithSenderObservation(system, sender, recipient, message, c.observationTrace(), timeout...)
}

func (c *Context) askWithSenderObservation(system bool, sender vivid.ActorRef, recipient vivid.ActorRef, message vivid.Message, parent observability.TraceContext, timeout ...time.Duration) vivid.Future[vivid.Message] {
	if c.system.requestsStopped() {
		return future.NewFutureFail[vivid.Message](vivid.ErrorActorSystemStopped)
	}
	owner := c
	// 显式转发的请求仍归属于本地发送方的生命周期。
	if sender != c.ref && sender.GetAddress() == c.ref.GetAddress() {
		value, _ := c.system.actorContexts.Load(sender.GetPath())
		ctx, ok := value.(*Context)
		if !ok {
			return future.NewFutureFail[vivid.Message](vivid.ErrorActorDeaded)
		}
		owner = ctx
	}
	generation := owner.requestEpoch.Load()
	if generation&1 != 0 {
		return future.NewFutureFail[vivid.Message](vivid.ErrorActorDeaded)
	}
	var askTimeout = c.options.DefaultAskTimeout
	if len(timeout) > 0 {
		askTimeout = timeout[0]
	}

	// Context 本身被构建后，其 ref 一定是有效的，此处错误可忽略。
	agentRef, _ := NewAgentRef(sender.(*Ref))
	// Future 的后台转发与实际 Ask 共用一条新链；系统入口没有可借用的当前身份。
	if c.observation != nil && c.system.observer.Mode() >= observability.Diagnostics && !parent.IsValid() {
		parent = c.system.observer.NewContext(parent)
	}
	futureIns := future.NewFuture[vivid.Message](c.captureMessageSender(parent, "", ""), askTimeout, func() {
		c.system.removeFuture(agentRef)
	})
	if err := c.system.appendFuture(agentRef, futureIns, owner, generation); err != nil {
		futureIns.Close(err)
		return futureIns
	}
	if c.observation != nil && !c.observation.metricsOnly {
		c.askObserved(system, agentRef.ref, recipient, message, parent, futureIns)
		return futureIns
	}
	if c.observation != nil {
		c.observeMetricFuture(futureIns)
	}

	if recipient.IsVirtual() {
		if err := c.system.dispatchVirtual(system, agentRef.ref, recipient, message, futureIns); err != nil {
			futureIns.Close(err)
		}
	} else {
		c.enqueueToMailbox(recipient, mailbox.NewEnvelop(system, agentRef.ref, recipient, message))
	}
	return futureIns
}

func (c *Context) Entrust(timeout time.Duration, task vivid.EntrustTask) vivid.Future[vivid.Message] {
	if c.system.requestsStopped() {
		return future.NewFutureFail[vivid.Message](vivid.ErrorActorSystemStopped)
	}
	generation := c.requestEpoch.Load()
	if generation&1 != 0 {
		return future.NewFutureFail[vivid.Message](vivid.ErrorActorDeaded)
	}
	if task == nil {
		return future.NewFutureFail[vivid.Message](vivid.ErrorFutureInvalid.WithMessage("no task to be executed"))
	}

	// 视为需要等待的 Future，避免 Future 还未结束 Actor 先关闭了
	agentRef, _ := NewAgentRef(c.ref.(*Ref))
	parent := observability.TraceContext{}
	if c.parent != nil {
		parent = c.observationTrace()
	}
	futureIns := future.NewFuture[vivid.Message](c.captureMessageSender(parent, "", ""), timeout, func() {
		c.system.removeFuture(agentRef)
	})
	if err := c.system.appendFuture(agentRef, futureIns, c, generation); err != nil {
		futureIns.Close(err)
		return futureIns
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				switch r := r.(type) {
				case error:
					futureIns.Close(vivid.ErrorFutureUnexpected.With(r))
				default:
					futureIns.Close(vivid.ErrorFutureUnexpected.With(fmt.Errorf("unexpected error: %v", r)))
				}
			}
		}()
		message, err := task.Run()
		if err != nil {
			futureIns.Close(err)
		} else {
			futureIns.EnqueueMessage(message)
		}
	}()
	return futureIns
}

func (c *Context) PipeTo(recipient vivid.ActorRef, message vivid.Message, forwarders vivid.ActorRefs, timeout ...time.Duration) string {
	trace, requestID, messageID := c.observationMetadata()
	return c.pipeTo(recipient, message, forwarders, trace, requestID, messageID, timeout...)
}

func (c *Context) pipeTo(recipient vivid.ActorRef, message vivid.Message, forwarders vivid.ActorRefs, trace observability.TraceContext, requestID, messageID string, timeout ...time.Duration) string {
	pipeId := uuid.NewString()
	if c.observation != nil && c.system.observer.Mode() >= observability.Diagnostics && !trace.IsValid() {
		trace = c.system.observer.NewContext(trace)
	}
	pipeFuture := c.askWithSenderObservation(false, c.ref, recipient, message, trace, timeout...)

	// 这种情况下虽然不会有任何目标收到消息，但是可以促使 recipient 执行任务
	if len(forwarders) == 0 {
		return pipeId
	}

	sender := c.captureMessageSender(trace, requestID, messageID)
	go func(pipeId string, future vivid.Future[vivid.Message]) {
		var pipeResult = &vivid.PipeResult{
			Id: pipeId,
		}

		pipeResult.Message, pipeResult.Error = future.Result()
		for _, forwarder := range forwarders {
			sender.Tell(forwarder, pipeResult)
		}

	}(pipeId, pipeFuture)
	return pipeId
}

func (c *Context) Available() bool {
	heartbeat, err := c.system.Probe(c.ref).Result()
	if err != nil {
		return false
	}
	return heartbeat.Available
}

func (c *Context) HandleEnvelop(envelop vivid.Envelop) {
	if c.observation != nil {
		c.observeLateReply(envelop)
	}
	if c.observation != nil && !c.observation.queueKnown {
		c.observation.Started(envelop)
		defer c.observation.Finished(envelop)
	}
	if mailbox.IsReceived(envelop) {
		defer mailbox.ReleaseReceived(envelop)
	}
	switch event := envelop.Message().(type) {
	case *deliveryEvent:
		if !event.valid() {
			return
		}
	case *topicEvent:
		if !event.valid() {
			return
		}
	}
	// 非运行状态下：
	// - 普通消息一律推入死信队列
	// - 系统消息在 killing 阶段仍需要处理（例如子 Actor 的 OnKilled 事件），否则终止流程无法闭环
	currentState := atomic.LoadInt32(&c.state)
	killingOrKilled := (currentState == killed) || (!envelop.System() && currentState != running) // 是否处于停止中或死亡状态
	if killingOrKilled && !c.zombie {
		// 如果是 killing 且多阶段终止流程，转由多阶段终止流程处理
		if currentState == killing && c.phaseKill != nil && !c.phaseKill.completed {
			c.handleMessage(envelop, c.phaseKill.behavior)
			return
		} // 是否处于僵尸状态
		if remoting.FailOutboundMessage(envelop.Message()) {
			return
		}
		c.observeDiscard(envelop)
		if _, ok := envelop.Message().(ves.DeathLetterEvent); ok {
			// 避免在已终止阶段将死信再次投递给自己，形成无限递归的死信风暴。
			return
		}
		c.system.TellSelf(ves.DeathLetterEvent{
			Envelope: envelop,
			Time:     time.Now(),
		})
		return
	}

	// 处理消息
	// 对于僵尸状态，用户逻辑都是执行过的，不应该再继续执行，否则可能会导致异常状态扩散
	// 僵尸状态的消息处理仅用作能正确的确保 Actor 被释放
	behavior := c.behaviorStack.Peek()
	if c.zombie {
		if remoting.FailOutboundMessage(envelop.Message()) {
			return
		}
		behavior = emptyBehavior
	}

	c.handleMessage(envelop, behavior)
}

func (c *Context) handleMessage(envelop vivid.Envelop, behavior vivid.Behavior) {
	c.envelop = envelop
	switch message := c.Message().(type) {
	case *asyncCompletion:
		c.onAsyncCompletion(message)
	case *vivid.OnLaunch:
		c.onLaunch(message, behavior)
	case *vivid.OnKill:
		c.onKill(message, behavior)
	case *vivid.OnKilled:
		c.onKilled(message, behavior)
	case *supervisionContext:
		c.onSupervise(message)
	case *messages.NoneArgsCommandMessage:
		c.onCommand(message)
	case *RestartMessage:
		c.onRestart(message, behavior)
	case *messages.PingMessage:
		c.onPing(message)
	case *messages.WatchMessage:
		c.onWatch(message)
	case *messages.UnwatchMessage:
		c.onUnwatch(message)
	case *phaseKill:
		c.onPhaseKill(message)
	default:
		if c.IsMetricsEnabled() {
			c.Metrics().Counter(metrics.MessagesProcessedTotalCounter).Inc()
		}
		c.executeBehaviorWithRecovery(behavior)
	}
}

func (c *Context) onPhaseKill(message *phaseKill) {
	// 重复通知及重启前的旧通知不能推进当前终止流程。
	if message == nil || message != c.phaseKill || message.completed || message.envelope == nil || atomic.LoadInt32(&c.state) != killing {
		return
	}
	// 多阶段终止流程结束
	c.envelop = message.envelope // 恢复 OnKill 消息
	message.envelope = nil
	message.completed = true
	c.doKill(c.Message().(*vivid.OnKill), c.behaviorStack.Peek())
}

func (c *Context) executeBehaviorWithRecovery(behavior vivid.Behavior) {
	if c.observation != nil && c.observation.metricsOnly {
		started := time.Now()
		c.observation.metrics.handlerStart.Record(0)
		defer c.finishMetricBehavior(started)
	} else if c.observation != nil {
		stage := c.beginBehaviorObservation()
		defer c.finishBehaviorObservation(stage)
	}
	defer func() {
		if r := recover(); r != nil {
			c.observePanic()
			switch m := c.Message().(type) {
			case *vivid.OnKill:
				// 此刻已经在停止流程中，记录日志并且继续执行停止流程，不再触发监管策略
				c.Logger().Error("on kill panic", log.String("path", c.ref.GetPath()), log.Any("error", r), log.String("stack", string(debug.Stack())))
			case *vivid.OnKilled:
				if atomic.LoadInt32(&c.state) != running || m.Ref.Equals(c.ref) {
					// 此刻已经在停止流程中，记录日志并且继续执行停止流程，不再触发监管策略
					c.Logger().Error("on kill panic", log.String("path", c.ref.GetPath()), log.Any("error", r), log.String("stack", string(debug.Stack())))
					return
				}
				// 其他 Actor 的死亡通知，触发监管策略
				c.failed(r)
			default:
				c.failed(r)
			}
		}
	}()
	behavior(c)
}

func (c *Context) onCommand(message *messages.NoneArgsCommandMessage) {
	switch message.Command {
	case messages.CommandPauseMailbox:
		c.mailbox.Pause()
		c.observationPaused(true)
		// 通知事件流
		c.EventStream().Publish(c, ves.ActorMailboxPausedEvent{
			ActorRef: c.ref,
			Type:     reflect.TypeOf(c.actor),
		})
	case messages.CommandResumeMailbox:
		c.mailbox.Resume()
		c.observationPaused(false)
		// 通知事件流
		c.EventStream().Publish(c, ves.ActorMailboxResumedEvent{
			ActorRef: c.ref,
			Type:     reflect.TypeOf(c.actor),
		})
	}
}

func (c *Context) Ping(target vivid.ActorRef, timeout ...time.Duration) (*vivid.Pong, error) {
	pingMessage := &messages.PingMessage{
		Time: time.Now(),
	}

	pongFuture := c.Ask(target, pingMessage, timeout...)
	pongMessage, err := pongFuture.Result()
	if err != nil {
		return nil, err
	}
	onPong := pongMessage.(*messages.PongMessage)
	return &vivid.Pong{
		PingTime:    onPong.Ping.Time,
		RespondTime: onPong.RespondTime,
	}, nil
}

func (c *Context) onPing(message *messages.PingMessage) {
	pongMessage := &messages.PongMessage{
		Ping:        message,
		RespondTime: time.Now(),
	}
	c.Reply(pongMessage)
}

func (c *Context) onWatch(_ *messages.WatchMessage) {
	sender := c.envelop.Sender()
	// 父节点不需要显式监听子节点，因为父节点会自动监听子节点
	if sender.Equals(c.parent) {
		c.Logger().Debug("parent does not need to watch child explicitly; this is handled by default", log.String("ref", c.ref.GetPath()), log.String("address", sender.GetAddress()), log.String("path", sender.GetPath()))
		return
	}

	// 如果已死，直接告知死亡（该路径可能永远无法触发，因为 Actor 死亡后，消息会被投递到死信）
	//if atomic.LoadInt32(&c.state) == killed {
	//	c.Logger().Debug("watcher already killed", log.String("ref", c.ref.GetPath()), log.String("address", sender.GetAddress()), log.String("path", sender.GetPath()))
	//	c.tell(false, sender, &vivid.OnKilled{Ref: c.ref})
	//	return
	//}

	// 检查是否已经监听
	full := fmt.Sprintf("%s@%s", sender.GetAddress(), sender.GetPath())
	if _, exists := c.watchers[full]; exists {
		c.Logger().Debug("watcher already exists", log.String("ref", c.ref.GetPath()), log.String("address", sender.GetAddress()), log.String("path", sender.GetPath()))
		return
	}

	if c.watchers == nil {
		c.watchers = make(map[string]vivid.ActorRef)
	}

	c.watchers[full] = sender
	c.Logger().Debug("watcher added", log.String("ref", c.ref.GetPath()), log.String("watcher", sender.String()))
	// 通知事件流
	c.EventStream().Publish(c, ves.ActorWatchedEvent{
		ActorRef: c.ref,
		Watcher:  sender,
	})
}

func (c *Context) onUnwatch(_ *messages.UnwatchMessage) {
	sender := c.envelop.Sender()
	full := fmt.Sprintf("%s@%s", sender.GetAddress(), sender.GetPath())
	if _, exists := c.watchers[full]; !exists {
		c.Logger().Debug("watcher not found", log.String("ref", c.ref.GetPath()), log.String("watcher", sender.String()))
		return
	}
	delete(c.watchers, full)
	c.Logger().Debug("watcher removed", log.String("ref", c.ref.GetPath()), log.String("watcher", sender.String()))
	// 通知事件流
	c.EventStream().Publish(c, ves.ActorUnwatchedEvent{
		ActorRef: c.ref,
		Watcher:  sender,
	})
}

func (c *Context) onRestart(message *RestartMessage, behavior vivid.Behavior) {
	// RestartMessage 仅来源于父 Actor 在处理 supervisionContext 后决定 Restart 时发送；
	// supervisionContext 仅来源于子 Actor 调用 failed()。
	//
	// 为什么在非 running 状态下不可能收到 RestartMessage：
	// 1. 同一失败链路：子失败时 state 仍为 running（failed() 不修改 state），父发 RestartMessage，
	//    子处理时 state 为 running，CAS 会成功。
	// 2. Restart 的 killing 过程：restarting!=nil 时，killed_handler 使用 recoverExec 处理 panic，
	//    不会调用 failed()，不会产生新的 RestartMessage。
	// 3. 普通 Kill 的 killing 过程：executeBehaviorWithRecovery 在 state!=running 时不再触发 failed()，
	//    故处理子 OnKilled 时 panic 不会产生新的 RestartMessage。
	//
	// 结论：该分支在任何路径下均不可达，故注释。
	// 注意：CAS 仍需执行以完成 running->killing 的状态转换。

	// if !atomic.CompareAndSwapInt32(&c.state, running, killing) {
	// 	return
	// }

	// 标记正在重启
	atomic.StoreInt32(&c.state, killing) // 取代上方 CAS 注释
	c.restarting = message
	c.observeStage(observability.KindActor, observability.PhaseRestart, observability.OutcomePending, observability.ReasonNone, 0)
	c.system.topics.restartOwner(c.ref.(*Ref).events)
	c.system.deliveries.restartOwner(c.ref.(*Ref).events)
	c.Logger().Debug("receive restart", log.String("path", c.ref.GetPath()), log.String("reason", message.Reason), log.Any("fault", message.Fault), log.String("stack", string(message.Stack)))

	// 通知事件流
	c.EventStream().Publish(c, ves.ActorRestartingEvent{
		ActorRef: c.ref,
		Type:     reflect.TypeOf(c.actor),
		Reason:   message.Reason,
		Fault:    message.Fault,
	})

	// 执行重启前的预处理
	// 该阶段主要是用户的自定义清理逻辑，发生异常应当记录错误并继续重启
	if preRestartActor, ok := c.actor.(vivid.PreRestartActor); ok {
		message.recoverExec(c.Logger(), "pre restart", false, func() error {
			return preRestartActor.OnPreRestart(c)
		})
	}

	// 结束自身，由于重启已经进行了优雅处理筛选，应当立即执行
	// 覆盖当前消息，以便在 onKill 中使用
	killMessage := &vivid.OnKill{
		Killer: c.ref,
		Poison: message.Poison,
		Reason: message.Reason,
	}
	c.envelop = mailbox.NewEnvelop(true, c.Sender(), c.ref, killMessage)
	c.doKill(killMessage, behavior)
}

func (c *Context) onKill(message *vivid.OnKill, behavior vivid.Behavior) {
	previous := running
	if c.zombie {
		// 重启失败保留 killed 状态，显式终止后同样只进入一次收尾。
		previous = killed
	}
	if !atomic.CompareAndSwapInt32(&c.state, previous, killing) {
		return
	}
	c.observeStage(observability.KindActor, observability.PhaseStop, observability.OutcomePending, observability.ReasonNone, 0)
	c.doKill(message, behavior)
}

func (c *Context) doKill(message *vivid.OnKill, behavior vivid.Behavior) {
	// c.Logger().Debug("receive kill",
	// 	log.String("path", c.ref.GetPath()),
	// 	log.Bool("restarting", c.restarting != nil),
	// 	log.Bool("zombie", c.zombie),
	// 	log.String("reason", message.Reason),
	// )

	// 检查是否存在多阶段终止流程，如果存在，此刻状态已为 killing，创建超时定时器后直接返回
	if c.phaseKill != nil && !c.phaseKill.completed {
		c.phaseKill.apply(c, c.envelop)
		c.executeBehaviorWithRecovery(behavior)
		c.Logger().Debug("phase kill applied", log.String("path", c.ref.GetPath()), log.Duration("timeout", c.phaseKill.timeout))
		return
	}

	// 清理所有正在等待自身的 Future
	c.system.removeFuturesByAgentPath(c.ref.GetPath(), vivid.ErrorActorDeaded)

	// 等待所有子 Actor 结束，假设是重启，子 Actor 不应该跟随重启，应该由父节点决定是否重启
	// 多阶段终止由 OnKill 收尾逻辑负责通知子节点，此处不再重复发送 OnKill，避免死信。
	if c.phaseKill == nil || !c.phaseKill.completed {
		if c.parent == nil {
			// 根节点与外部创建共享名单，投递必须在快照锁外执行。
			for _, child := range c.Children() {
				c.Kill(child, message.Poison, message.Reason)
			}
		} else {
			for _, child := range c.children {
				c.Kill(child, message.Poison, message.Reason)
			}
		}
	}

	// 宣告自己进入死亡中，多阶段流程已在等待前执行过 OnKill，重启时也不重复执行。
	if c.restarting != nil && c.phaseKill == nil {
		// 失败意味着资源可能无法正确释放，但不应阻止新实例的创建。
		// 可能存在资源泄漏，应当记录警告
		logger := c.Logger()
		if !c.restarting.recoverExec(logger, "on kill", false, func() error {
			behavior(c)
			return nil
		}) {
			logger.Warn("restart kill failed; resources may not have been properly released", log.String("path", c.ref.GetPath()), log.String("reason", c.restarting.Reason), log.Any("fault", c.restarting.Fault), log.String("stack", string(c.restarting.Stack)))
		}
	} else if c.phaseKill == nil {
		c.executeBehaviorWithRecovery(behavior)
	}

	// 尝试确认死亡
	c.onKilled(&vivid.OnKilled{Ref: c.ref}, behavior)
}

func (c *Context) onKilled(message *vivid.OnKilled, behavior vivid.Behavior) {
	handler := newKilledHandler(c, message, behavior)

	v := chain.NewVoid()
	if c.zombie {
		handler.handleChildDeath()
		handler.checkAndMarkKilled()
		if !handler.shouldContinue {
			return
		}
		// 最终终止后按 killed 丢弃迟到消息，不再进入僵尸清理。
		c.zombie = false
		c.restarting = nil
		handler.prepareSelfKilledMessage()
		handler.restarting = false
		handler.cleanupRequests()
		handler.cleanupScheduler()
		handler.cleanupIfNotRestarting()
		return
	}

	v.Append(chain.VoidFN(handler.handleChildDeath)).
		Append(chain.VoidFN(handler.checkAndMarkKilled)).
		Append(chain.VoidFN(handler.prepareSelfKilledMessage)).
		Append(chain.VoidFN(handler.executeBehavior)).
		Append(chain.VoidFN(handler.cleanupRequests)).
		Append(chain.VoidFN(handler.cleanupScheduler)).
		Append(chain.VoidFN(handler.cleanupIfNotRestarting)).
		Append(chain.VoidFN(handler.handleRestart)).
		Run()
}

func (c *Context) Message() vivid.Message {
	return c.envelop.Message()
}

func generateBehaviorOptions(options ...vivid.BehaviorOption) *vivid.BehaviorOptions {
	var opts = &vivid.BehaviorOptions{
		DiscardOld: true,
	}
	for _, option := range options {
		option(opts)
	}
	return opts
}

func (c *Context) Become(behavior vivid.Behavior, options ...vivid.BehaviorOption) {
	var opts = generateBehaviorOptions(options...)

	if opts.DiscardOld {
		c.behaviorStack.Clear()
	}
	c.behaviorStack.Push(behavior)
}

func (c *Context) UnBecome(options ...vivid.BehaviorOption) {
	var opts = generateBehaviorOptions(options...)

	if opts.DiscardOld {
		c.behaviorStack.Clear()
	} else {
		c.behaviorStack.Pop()
	}

	if c.behaviorStack.Len() == 0 {
		c.behaviorStack.Push(c.actor.OnReceive)
	}
}

func (c *Context) Kill(ref vivid.ActorRef, poison bool, reason ...string) {
	// poison 为 true 时，作为用户消息处理，否则作为系统消息处理
	c.tell(!poison, ref, &vivid.OnKill{
		Killer: c.ref,
		Poison: poison,
		Reason: strings.Join(reason, ", "),
	})
}

func (c *Context) Children() vivid.ActorRefs {
	if c.parent == nil {
		c.system.rootChildrenLock.Lock()
		defer c.system.rootChildrenLock.Unlock()
	}
	children := make(vivid.ActorRefs, 0, len(c.children))
	for _, child := range c.children {
		children = append(children, child)
	}
	return children
}

func (c *Context) addChild(ref vivid.ActorRef) {
	if c.parent == nil {
		c.system.rootChildrenLock.Lock()
		defer c.system.rootChildrenLock.Unlock()
	}
	if c.children == nil {
		c.children = make(map[vivid.ActorPath]vivid.ActorRef)
	}
	c.children[ref.GetPath()] = ref
}

func (c *Context) hasChildren() bool {
	if c.parent == nil {
		c.system.rootChildrenLock.Lock()
		defer c.system.rootChildrenLock.Unlock()
	}
	return len(c.children) != 0
}

func (c *Context) failed(fault vivid.Message) {
	// 记录第一现场，且挂起当前 Actor 的消息处理并且向父级 Actor 发送监督上下文以触发父级 Actor 的监督策略
	c.mailbox.Pause()
	c.observationPaused(true)
	supervisionContext := newSupervisionContext(c.ref, fault)
	c.Logger().Error("supervision: actor failed", log.String("id", supervisionContext.ID()), log.String("path", c.ref.GetPath()), log.String("fault_type", fmt.Sprintf("%T", fault)), log.Any("fault", fault), log.Stack("stack", supervisionContext.FaultStack()))

	c.tell(true, c.parent, supervisionContext)
	// 通知事件流
	c.EventStream().Publish(c, ves.ActorFailedEvent{
		ActorRef: c.ref,
		Type:     reflect.TypeOf(c.actor),
		Fault:    fault,
	})
	// 通知事件流：邮箱暂停
	c.EventStream().Publish(c, ves.ActorMailboxPausedEvent{
		ActorRef: c.ref,
		Type:     reflect.TypeOf(c.actor),
	})
}

// Failed 对于 vivid.ActorContext 的实现，该函数是并发安全的
func (c *Context) Failed(fault vivid.Message) {
	panic(fault) // 确保 failed 后立刻触发 panic，避免在之后继续执行其他逻辑
}

func (c *Context) onSupervise(supervisionContext *supervisionContext) {
	// 记录该 Actor 接管本次故障的后续处理
	c.Logger().Debug("supervision: takeover", log.String("id", supervisionContext.ID()), log.String("supervisor_path", c.ref.GetPath()))
	supervise(c, supervisionContext)
	var (
		targets  vivid.ActorRefs
		decision vivid.SupervisionDecision
		reason   string
	)

	// 获取影响的目标和决策
	supervisionStrategy := c.options.SupervisionStrategy
	if supervisionStrategy == nil {
		supervisionStrategy = c.system.options.SupervisionStrategy
	}

	targets, decision, reason = supervisionStrategy.Supervise(supervisionContext)

	// 暂停所有目标的邮箱消息处理
	mailboxPauseMessage := messages.CommandPauseMailbox.Build()
	for _, target := range targets {
		c.tell(true, target, mailboxPauseMessage)
	}
	supervisionContext.applyDecision(c, targets, decision, reason)
}

// 目前该消息暂无任何字段，将其固化避免额外的内存分配
var watchMessage = new(messages.WatchMessage)

func (c *Context) Watch(ref vivid.ActorRef) {
	c.tell(true, ref, watchMessage)
}

// 目前该消息暂无任何字段，将其固化避免额外的内存分配
var unwatchMessage = new(messages.UnwatchMessage)

func (c *Context) Unwatch(ref vivid.ActorRef) {
	c.tell(true, ref, unwatchMessage)
}

func (c *Context) onLaunch(_ *vivid.OnLaunch, behavior vivid.Behavior) {
	if c.observation != nil {
		defer func() {
			outcome, reason := c.observationOutcome()
			c.observeStage(observability.KindActor, observability.PhaseSpawn, outcome, reason, time.Since(c.launchTime))
		}()
	}
	c.executeBehaviorWithRecovery(behavior)
	// 通知事件流
	c.EventStream().Publish(c, ves.ActorLaunchedEvent{
		ActorRef: c.ref,
		Type:     reflect.TypeOf(c.actor),
		Duration: time.Since(c.launchTime),
	})
}
