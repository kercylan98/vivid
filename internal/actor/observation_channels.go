package actor

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
)

// 通道记录只保存关联身份，不持有消息、Codec 或业务错误。
// 每次接纳拥有独立阶段起点；关闭释放额度不能冒充显式确认。
type channelObservation struct {
	observer             *observability.Observer
	trace                observability.TraceContext
	requestID, messageID string
	started              time.Time
}

var channelAttempts atomic.Uint64

func (o *channelObservation) recordAttempt(kind observability.Kind, phase observability.Phase, logicalAttempt uint64) {
	if o == nil {
		return
	}
	n := channelAttempts.Add(1)
	id := ""
	if o.observer.Mode() >= observability.Diagnostics {
		id = fmt.Sprintf("%s/%d", o.observer.SystemID(), n)
	}
	o.observer.Record(observability.Event{Context: o.trace, RequestID: o.requestID, MessageID: o.messageID, AttemptID: id, Kind: kind, Phase: phase, Outcome: observability.OutcomeOK, Layer: "consumer", Value: int64(logicalAttempt)})
}

func (s *System) observeChannel(e vivid.Envelop) *channelObservation {
	return s.observeChannelParent(observability.TraceContext{}, e)
}

func (s *System) observeChannelParent(parent observability.TraceContext, e vivid.Envelop) *channelObservation {
	if s.observer == nil {
		return nil
	}
	trace := parent
	var requestID, messageID string
	if e != nil {
		trace, requestID, messageID = envelopObservation(e)
	}
	if s.observer.Mode() >= observability.Diagnostics && (e == nil || !trace.IsValid()) {
		trace = s.observer.NewContext(trace)
		messageID = trace.SpanString()
	}
	return &channelObservation{observer: s.observer, trace: trace, requestID: requestID, messageID: messageID, started: time.Now()}
}

func (o *channelObservation) child() *channelObservation {
	if o == nil {
		return nil
	}
	next := *o
	if o.observer.Mode() >= observability.Diagnostics {
		next.trace = o.observer.NewContext(o.trace)
		next.messageID = next.trace.SpanString()
	}
	next.started = time.Now()
	return &next
}

func (o *channelObservation) record(kind observability.Kind, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, elapsed bool) {
	if o == nil {
		return
	}
	var duration time.Duration
	if elapsed {
		duration = time.Since(o.started)
	}
	layer := "consumer"
	if kind == observability.KindTopic {
		layer = "subscription"
		if phase == observability.PhaseSend {
			layer = "publisher"
		}
	}
	o.observer.Record(observability.Event{Context: o.trace, RequestID: o.requestID, MessageID: o.messageID, Kind: kind, Phase: phase, Outcome: outcome, Reason: reason, Duration: duration, Layer: layer})
}
