package actor

import (
	"errors"
	"github.com/google/uuid"
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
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
func (c *Context) TryTell(recipient vivid.ActorRef, message vivid.Message) error {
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
	e := mailbox.NewEnvelop(false, c.ref, recipient, message)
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
	for {
		select {
		case <-closed:
			return false
		case <-invalid:
			return false
		default:
		}
		err := s.TryTell(ref, event)
		if err == nil {
			return true
		}
		if errors.Is(err, vivid.ErrorMailboxAdmissionUnsupported) {
			s.Tell(ref, event)
			return true
		}
		waitingInitialization := false
		if errors.Is(err, vivid.ErrorActorDeaded) {
			s.actorInitLock.Lock()
			initializing := s.initializingActors[ref.GetPath()]
			if local, ok := ref.(*Ref); ok && initializing != nil && initializing.ref.(*Ref).events == local.events && !local.events.closed.Load() {
				waitingInitialization = true
			}
			s.actorInitLock.Unlock()
		}
		if !errors.Is(err, vivid.ErrorMailboxOverloaded) && !waitingInitialization {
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

func (s *System) TryTell(recipient vivid.ActorRef, message vivid.Message) error {
	s.statusLock.Lock()
	status := s.status
	s.statusLock.Unlock()
	if status == ready || status == starting {
		return vivid.ErrorActorSystemNotStarted
	}
	if status == stopping || status == stop {
		return vivid.ErrorActorSystemStopped
	}
	return s.Context.TryTell(recipient, message)
}
