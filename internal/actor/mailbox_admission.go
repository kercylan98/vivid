package actor

import (
	"errors"
	"github.com/google/uuid"
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/observability"
	"path"
	"strings"
	"sync/atomic"
	"time"
)

func (c *Context) defaultMailbox(handler vivid.EnvelopHandler) vivid.Mailbox {
	if c.options.MailboxCapacity > 0 {
		return mailbox.NewBoundedMailbox(c.options.MailboxCapacity, handler, c.rejectMailbox)
	}
	return mailbox.NewUnboundedMailbox(256, handler)
}

// rejectMailbox 只将框架 Future 的请求明确失败，普通 Tell 通过死信观察，不向业务发送者注入错误。
func (c *Context) rejectMailbox(e vivid.Envelop) {
	c.rejectMailboxWith(e, vivid.ErrorMailboxOverloaded)
}
func (c *Context) rejectMailboxWith(e vivid.Envelop, err error) {
	if c.observation != nil {
		trace, requestID, messageID := envelopObservation(e)
		outcome, reason := observationError(err)
		c.observeCaptured(trace, requestID, messageID, observability.KindMessage, observability.PhaseReject, outcome, reason, 0)
	}
	defer mailbox.ReleaseReceived(e)
	if sender := e.Sender(); sender != nil {
		name := path.Base(sender.GetPath())
		if strings.HasPrefix(name, agentFutureMarker) {
			if _, parseErr := uuid.Parse(strings.TrimPrefix(name, agentFutureMarker)); parseErr == nil {
				c.system.Tell(sender, err)
			}
		}
	}
	c.system.HandleFailedRemotingEnvelop(e)
}

// RejectRemoteEnvelop 将接收端明确拒绝反馈给框架请求；普通 Tell 保留死信语义。
func (s *System) RejectRemoteEnvelop(e vivid.Envelop, err error) { s.Context.rejectMailboxWith(e, err) }
func (c *Context) TryTell(recipient vivid.ActorRef, message vivid.Message) error {
	trace, requestID, _ := c.observationMetadata()
	return c.tryTellWithObservation(recipient, message, trace, requestID)
}

func (c *Context) tryTellWithObservation(recipient vivid.ActorRef, message vivid.Message, trace observability.TraceContext, requestID string) error {
	if c.system.requestsStopped() {
		return vivid.ErrorActorSystemStopped
	}
	ref, ok := recipient.(*Ref)
	if !ok || ref == nil || ref.IsVirtual() || ref.GetAddress() != c.ref.GetAddress() {
		return vivid.ErrorIllegalArgument
	}
	var target *Context
	if ref.GetPath() == "/" {
		target = c.system.Context
	} else if value, exists := c.system.actorContexts.Load(ref.GetPath()); exists {
		target, _ = value.(*Context)
	}
	if target == nil || atomic.LoadInt32(&target.state) != running || ref.events != nil && ref.events != target.ref.(*Ref).events {
		return vivid.ErrorActorDeaded
	}
	if _, ok := message.(*vivid.OnKill); ok {
		c.system.markActorAsClosing(recipient)
	}
	var e vivid.Envelop = mailbox.NewEnvelop(false, c.ref, recipient, message)
	if c.observation != nil {
		e = c.newObservedEnvelop(false, c.ref, recipient, message, trace, requestID)
	}
	switch m := target.mailbox.(type) {
	case vivid.AdmissionMailbox:
		return m.TryEnqueue(e)
	case *mailbox.UnboundedMailbox:
		m.Enqueue(e)
		return nil
	default:
		return vivid.ErrorMailboxAdmissionUnsupported
	}
}

// forwardConsumer 在普通邮箱满时持有当前有界事件，不生成新的中间队列。
func (s *System) forwardConsumer(ref vivid.ActorRef, event vivid.Message, closed, invalid <-chan struct{}) bool {
	// 通道后台任务只使用已接纳事件的身份，不能读取根 Actor 当前消息。
	var observation *channelObservation
	switch message := event.(type) {
	case *topicEvent:
		observation = message.observation
	case *deliveryEvent:
		observation = message.observation
	}
	var trace observability.TraceContext
	var requestID, messageID string
	if observation != nil {
		trace, requestID, messageID = observation.trace, observation.requestID, observation.messageID
	}
	for {
		select {
		case <-closed:
			return false
		case <-invalid:
			return false
		default:
		}
		err := s.tryTellWithObservation(ref, event, trace, requestID)
		if err == nil {
			return true
		}
		if errors.Is(err, vivid.ErrorMailboxAdmissionUnsupported) {
			if s.observer != nil {
				_ = s.Context.tellObserved(false, s.ref, ref, event, trace, requestID, messageID)
			} else {
				s.Tell(ref, event)
			}
			return true
		}
		// 重启沿用原登记；收尾期间等待其恢复或最终关闭，不把暂时不可处理当成实例死亡。
		waitingOwner := errors.Is(err, vivid.ErrorActorDeaded) && s.consumerOwner(ref) != nil
		if !errors.Is(err, vivid.ErrorMailboxOverloaded) && !waitingOwner {
			return false
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-closed:
			timer.Stop()
			return false
		case <-invalid:
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// consumerOwner 仅识别仍持有原生命周期的本地实例，不能跟随同路径的新 Actor。
func (s *System) consumerOwner(ref vivid.ActorRef) *Context {
	local, ok := ref.(*Ref)
	if !ok || local.events == nil || local.events.closed.Load() {
		return nil
	}
	s.actorInitLock.Lock()
	owner := s.initializingActors[local.GetPath()]
	if local.GetPath() == "/" {
		owner = s.Context
	} else if current, exists := s.actorContexts.Load(local.GetPath()); exists {
		owner, _ = current.(*Context)
	}
	s.actorInitLock.Unlock()
	if owner == nil || owner.ref.(*Ref).events != local.events || local.events.closed.Load() {
		return nil
	}
	return owner
}

func (s *System) TryTell(recipient vivid.ActorRef, message vivid.Message) error {
	return s.tryTellWithObservation(recipient, message, observability.TraceContext{}, "")
}

func (s *System) tryTellWithObservation(recipient vivid.ActorRef, message vivid.Message, trace observability.TraceContext, requestID string) error {
	s.statusLock.Lock()
	status := s.status
	s.statusLock.Unlock()
	if status == ready || status == starting {
		return vivid.ErrorActorSystemNotStarted
	}
	if status == stopping || status == stop {
		return vivid.ErrorActorSystemStopped
	}
	return s.Context.tryTellWithObservation(recipient, message, trace, requestID)
}
