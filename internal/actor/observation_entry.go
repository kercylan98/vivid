package actor

import (
	"strings"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/messages"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
)

// capturedMessageSender 固定登记时的值身份；后台转发不访问当前信封或行为状态。
// 身份仅用于观测，投递、虚拟路由和生命周期准入继续沿用原入口。
type capturedMessageSender struct {
	owner                *Context
	trace                observability.TraceContext
	requestID, messageID string
}

func (c *Context) captureMessageSender(trace observability.TraceContext, requestID, messageID string) future.MessageSender {
	if c.observation == nil || c.observation.metricsOnly {
		return c
	}
	if c.system.observer.Mode() >= observability.Diagnostics && !trace.IsValid() {
		trace = c.system.observer.NewContext(trace)
	}
	return &capturedMessageSender{owner: c, trace: trace, requestID: requestID, messageID: messageID}
}

func (s *capturedMessageSender) Tell(recipient vivid.ActorRef, message vivid.Message) {
	if recipient == nil {
		// nil 仍沿用死信入口，但不从根 Actor 借用身份。
		e := s.owner.newObservedEnvelop(false, s.owner.ref, nil, message, s.trace, s.requestID)
		s.owner.system.mailbox.Enqueue(e)
		return
	}
	if err := s.owner.tellObserved(false, s.owner.ref, recipient, message, s.trace, s.requestID, s.messageID); err != nil {
		s.owner.Logger().Error("failed to forward", log.String("recipient", recipient.GetPath()), log.Any("error", err))
	}
}

func (s *System) PipeTo(recipient vivid.ActorRef, message vivid.Message, forwarders vivid.ActorRefs, timeout ...time.Duration) string {
	return s.Context.pipeTo(recipient, message, forwarders, observability.TraceContext{}, "", "", timeout...)
}

func (s *System) Ping(target vivid.ActorRef, timeout ...time.Duration) (*vivid.Pong, error) {
	message := &messages.PingMessage{Time: time.Now()}
	value, err := s.Ask(target, message, timeout...).Result()
	if err != nil {
		return nil, err
	}
	pong := value.(*messages.PongMessage)
	return &vivid.Pong{PingTime: pong.Ping.Time, RespondTime: pong.RespondTime}, nil
}

func (s *System) Kill(ref vivid.ActorRef, poison bool, reason ...string) {
	if s.observer == nil {
		s.Context.Kill(ref, poison, reason...)
		return
	}
	message := &vivid.OnKill{Killer: s.ref, Poison: poison, Reason: strings.Join(reason, ", ")}
	if err := s.Context.tellObserved(!poison, s.ref, ref, message, observability.TraceContext{}, "", ""); err != nil {
		s.Logger().Error("failed to kill", log.String("recipient", ref.GetPath()), log.Any("error", err))
	}
}
