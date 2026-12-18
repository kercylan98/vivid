package remoting

import (
	"encoding/binary"
	"errors"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
)

const maxObservationID = 256

var errObservationMetadata = errors.New("invalid remoting observation metadata")

type observationMetadata struct {
	context          observability.TraceContext
	message, request string
}

type observationCarrier interface {
	ObservationContext() observability.TraceContext
	ObservationMessageID() string
	ObservationRequestID() string
}

func envelopObservation(envelop vivid.Envelop) observationMetadata {
	// 框架资源包装只解包，不改变其持有和完成顺序。
	for i := 0; envelop != nil && i < 8; i++ {
		if carrier, ok := envelop.(observationCarrier); ok {
			return observationMetadata{carrier.ObservationContext(), carrier.ObservationMessageID(), carrier.ObservationRequestID()}
		}
		unwrapper, ok := envelop.(interface{ UnwrapEnvelop() vivid.Envelop })
		if !ok {
			break
		}
		envelop = unwrapper.UnwrapEnvelop()
	}
	return observationMetadata{}
}

func validObservationID(s string) bool {
	if len(s) > maxObservationID || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (m observationMetadata) empty() bool { return m == observationMetadata{} }
func (m observationMetadata) valid() bool {
	return (m.context == observability.TraceContext{} || m.context.IsValid()) && m.context.Flags & ^byte(1) == 0 && validObservationID(m.message) && validObservationID(m.request)
}

// 观测头使用固定上界，在转换字符串前先检查全部长度。
func encodeObservation(m observationMetadata) ([]byte, error) {
	if m.empty() {
		return nil, nil
	}
	if !m.valid() {
		return nil, errObservationMetadata
	}
	b := make([]byte, 38+len(m.message)+len(m.request))
	b[0] = 1
	copy(b[1:17], m.context.TraceID[:])
	copy(b[17:25], m.context.SpanID[:])
	copy(b[25:33], m.context.ParentSpanID[:])
	b[33] = m.context.Flags
	binary.BigEndian.PutUint16(b[34:36], uint16(len(m.message)))
	binary.BigEndian.PutUint16(b[36:38], uint16(len(m.request)))
	copy(b[38:], m.message)
	copy(b[38+len(m.message):], m.request)
	return b, nil
}

func decodeObservation(b []byte) (observationMetadata, error) {
	var m observationMetadata
	if len(b) == 0 {
		return m, nil
	}
	if len(b) < 38 || len(b) > 38+2*maxObservationID || b[0] != 1 {
		return m, errObservationMetadata
	}
	ml, rl := int(binary.BigEndian.Uint16(b[34:36])), int(binary.BigEndian.Uint16(b[36:38]))
	if ml > maxObservationID || rl > maxObservationID || len(b) != 38+ml+rl {
		return m, errObservationMetadata
	}
	copy(m.context.TraceID[:], b[1:17])
	copy(m.context.SpanID[:], b[17:25])
	copy(m.context.ParentSpanID[:], b[25:33])
	m.context.Flags = b[33]
	m.message, m.request = string(b[38:38+ml]), string(b[38+ml:])
	if !m.valid() || m.empty() {
		return observationMetadata{}, errObservationMetadata
	}
	return m, nil
}

type observedEnvelop struct {
	vivid.Envelop
	metadata observationMetadata
}

func (e *observedEnvelop) ObservationContext() observability.TraceContext { return e.metadata.context }
func (e *observedEnvelop) ObservationMessageID() string                   { return e.metadata.message }
func (e *observedEnvelop) ObservationRequestID() string                   { return e.metadata.request }
func (e *observedEnvelop) UnwrapEnvelop() vivid.Envelop                   { return e.Envelop }
func (e *ownedEnvelop) UnwrapEnvelop() vivid.Envelop                      { return e.Envelop }
func (e *outboundEnvelop) UnwrapEnvelop() vivid.Envelop                   { return e.Envelop }

func recordRemoting(observer *observability.Observer, m observationMetadata, peer string, phase observability.Phase, outcome observability.Outcome, reason observability.Reason, started time.Time) {
	if !observer.Enabled() {
		return
	}
	duration := time.Duration(0)
	if !started.IsZero() {
		duration = time.Since(started)
	}
	observer.Record(observability.Event{Kind: observability.KindRemoting, Phase: phase, Outcome: outcome, Reason: reason, Context: m.context, MessageID: m.message, RequestID: m.request, Peer: peer, Duration: duration})
}
