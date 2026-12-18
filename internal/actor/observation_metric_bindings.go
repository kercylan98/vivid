package actor

import (
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

// 每实例只有固定数量的常用句柄，动态失败组合继续使用受限系列登记。
type actorMetricBindings struct {
	send, enqueue, mailboxStart, mailboxReturn observability.MetricHandle
	handlerStart, handlerReturn, reply         observability.MetricHandle
	requestSend, requestComplete               observability.MetricHandle
	spawnPending, spawnOK                      observability.MetricHandle
}

func newActorMetricBindings(observer *observability.Observer) *actorMetricBindings {
	bind := func(kind observability.Kind, phase observability.Phase, layer string, outcome observability.Outcome) observability.MetricHandle {
		return observer.BindMetric(observability.Event{Kind: kind, Phase: phase, Layer: layer, Outcome: outcome, Reason: observability.ReasonNone})
	}
	return &actorMetricBindings{
		send:            bind(observability.KindMessage, observability.PhaseSend, "mailbox", observability.OutcomePending),
		enqueue:         bind(observability.KindMessage, observability.PhaseEnqueue, "mailbox", observability.OutcomeOK),
		mailboxStart:    bind(observability.KindMessage, observability.PhaseStart, "mailbox", observability.OutcomeOK),
		mailboxReturn:   bind(observability.KindMessage, observability.PhaseReturn, "mailbox", observability.OutcomeOK),
		handlerStart:    bind(observability.KindMessage, observability.PhaseStart, "handler", observability.OutcomeOK),
		handlerReturn:   bind(observability.KindMessage, observability.PhaseReturn, "handler", observability.OutcomeOK),
		reply:           bind(observability.KindMessage, observability.PhaseReply, "mailbox", observability.OutcomeOK),
		requestSend:     bind(observability.KindRequest, observability.PhaseSend, "", observability.OutcomePending),
		requestComplete: bind(observability.KindRequest, observability.PhaseComplete, "", observability.OutcomeOK),
		spawnPending:    bind(observability.KindActor, observability.PhaseSpawn, "", observability.OutcomePending),
		spawnOK:         bind(observability.KindActor, observability.PhaseSpawn, "", observability.OutcomeOK),
	}
}

func (b *actorMetricBindings) record(kind observability.Kind, phase observability.Phase, layer string, outcome observability.Outcome, reason observability.Reason, duration time.Duration) bool {
	if reason != observability.ReasonNone {
		return false
	}
	if kind == observability.KindMessage {
		if layer == "mailbox" {
			if phase == observability.PhaseSend && outcome == observability.OutcomePending {
				b.send.Record(duration)
				return true
			}
			if outcome != observability.OutcomeOK {
				return false
			}
			switch phase {
			case observability.PhaseEnqueue:
				b.enqueue.Record(duration)
			case observability.PhaseStart:
				b.mailboxStart.Record(duration)
			case observability.PhaseReturn:
				b.mailboxReturn.Record(duration)
			case observability.PhaseReply:
				b.reply.Record(duration)
			default:
				return false
			}
			return true
		}
		if layer == "handler" && outcome == observability.OutcomeOK {
			if phase == observability.PhaseStart {
				b.handlerStart.Record(duration)
				return true
			}
			if phase == observability.PhaseReturn {
				b.handlerReturn.Record(duration)
				return true
			}
		}
	}
	if layer != "" {
		return false
	}
	if kind == observability.KindRequest {
		if phase == observability.PhaseSend && outcome == observability.OutcomePending {
			b.requestSend.Record(duration)
			return true
		}
		if phase == observability.PhaseComplete && outcome == observability.OutcomeOK {
			b.requestComplete.Record(duration)
			return true
		}
	}
	if kind == observability.KindActor && phase == observability.PhaseSpawn {
		if outcome == observability.OutcomePending {
			b.spawnPending.Record(duration)
			return true
		}
		if outcome == observability.OutcomeOK {
			b.spawnOK.Record(duration)
			return true
		}
	}
	return false
}
