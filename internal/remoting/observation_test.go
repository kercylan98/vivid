package remoting

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func testObservationMetadata() observationMetadata {
	return observationMetadata{context: observability.TraceContext{TraceID: [16]byte{1}, SpanID: [8]byte{2}, ParentSpanID: [8]byte{3}, Flags: 1}, message: "message-1", request: "request-1"}
}

type observationDelayedConn struct{ *batchWriterConn }

func (c observationDelayedConn) Write(b []byte) (int, error) {
	time.Sleep(2 * time.Millisecond)
	return c.batchWriterConn.Write(b)
}

func TestObservationWire_ValidationAndTruncation(t *testing.T) {
	m := testObservationMetadata()
	b, err := encodeObservation(m)
	require.NoError(t, err)
	actual, err := decodeObservation(b)
	require.NoError(t, err)
	require.Equal(t, m, actual)
	for end := 1; end < len(b); end++ {
		_, err := decodeObservation(b[:end])
		require.Error(t, err)
	}
	for _, mutate := range []func([]byte){
		func(b []byte) { b[0] = 2 },
		func(b []byte) { clear(b[1:17]) },
		func(b []byte) { b[33] = 2 },
		func(b []byte) { b[34], b[35] = 255, 255 },
		func(b []byte) { b[38] = 0xff },
		func(b []byte) { b[38] = '\n' },
	} {
		bad := bytes.Clone(b)
		mutate(bad)
		_, err := decodeObservation(bad)
		require.Error(t, err)
	}
	_, err = decodeObservation(append(bytes.Clone(b), 0))
	require.Error(t, err)
	m.message = strings.Repeat("x", maxObservationID+1)
	_, err = encodeObservation(m)
	require.Error(t, err)
	metricsOnly := observationMetadata{message: "metric-message"}
	b, err = encodeObservation(metricsOnly)
	require.NoError(t, err)
	actual, err = decodeObservation(b)
	require.NoError(t, err)
	require.Equal(t, metricsOnly, actual)
}

func TestObservationWriter_PreservesPayloadAndOwnership(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Trace, SampleRate: 1})
	require.NoError(t, err)
	writer, ctx, conn := newBatchWriterTest()
	writer.session.conn = observationDelayedConn{conn}
	writer.observation = observer
	original := batchEnvelop("business")
	m := testObservationMetadata()
	envelope := &observedEnvelop{Envelop: original, metadata: m}
	completed := 0
	owned := NewOwnedEnvelop(envelope, func(bool) { completed++ })
	admission := NewOutboundAdmission(vivid.ActorSystemRemotingOptions{MaxPendingEnvelops: 2, MaxTotalPendingEnvelops: 2}, nil, nil)
	reserved, err := admission.reserve(owned)
	require.NoError(t, err)
	size, drop, err := writer.writeEnvelop(ctx, reserved)
	require.NoError(t, err)
	require.False(t, drop)
	require.Equal(t, conn.Len(), size)
	frame, err := ReadFrame(bytes.NewReader(conn.Bytes()), nil, FrameReadLimits{MaxControlLen: maxFrameControlLen, MaxDataLen: maxFrameDataLen})
	require.NoError(t, err)
	actual, err := decodeObservation(frame.ControlData)
	require.NoError(t, err)
	require.Equal(t, m, actual)
	plain, err := encodeEnvelop(writer.codec, original)
	require.NoError(t, err)
	require.Equal(t, plain, frame.Data)
	require.Zero(t, completed)
	finishOutboundEnvelop(reserved, true)
	require.Equal(t, 1, completed)
	events := observer.ReadEvents(observability.Query{}).Events
	require.Len(t, events, 2)
	require.Equal(t, observability.PhaseEncode, events[0].Phase)
	require.Equal(t, observability.PhaseWrite, events[1].Phase)
	require.Equal(t, observability.OutcomeOK, events[1].Outcome)
	require.Equal(t, m.context, events[1].Context)
	require.Positive(t, events[1].Duration)
}

func TestObservationOff_EmptyWireAndReceiveRelease(t *testing.T) {
	writer, ctx, conn := newBatchWriterTest()
	envelope := &observedEnvelop{Envelop: batchEnvelop("business"), metadata: testObservationMetadata()}
	_, _, err := writer.writeEnvelop(ctx, envelope)
	require.NoError(t, err)
	frame, err := ReadFrame(bytes.NewReader(conn.Bytes()), nil, FrameReadLimits{MaxControlLen: maxFrameControlLen, MaxDataLen: maxFrameDataLen})
	require.NoError(t, err)
	require.Empty(t, frame.ControlData)
	box := new(mailbox.UnboundedMailbox)
	budget := mailbox.NewReceiveBudget(1, 100, 1, 100)
	received, err := box.ReserveReceive(envelope, 1, budget)
	require.NoError(t, err)
	require.Equal(t, envelope.metadata, envelopObservation(received))
	_, err = box.ReserveReceive(envelope, 1, budget)
	require.Error(t, err)
	mailbox.ReleaseReceived(received)
	mailbox.ReleaseReceived(received)
	_, err = box.ReserveReceive(envelope, 1, budget)
	require.NoError(t, err)
	box.CloseReceive()
}

type observationReceiveMailbox struct {
	vivid.Mailbox
	budgetBox mailbox.UnboundedMailbox
	messages  []vivid.Envelop
}

func (m *observationReceiveMailbox) Enqueue(e vivid.Envelop) { m.messages = append(m.messages, e) }
func (m *observationReceiveMailbox) ReserveReceive(e vivid.Envelop, size int, b *mailbox.ReceiveBudget) (vivid.Envelop, error) {
	return m.budgetBox.ReserveReceive(e, size, b)
}

type observationReceiveTarget struct {
	ActorSystemEnvelopTarget
	box *observationReceiveMailbox
}

func (*observationReceiveTarget) ParseRef(string) (vivid.ActorRef, error) {
	return &admissionTestRef{address: "local:1"}, nil
}
func (t *observationReceiveTarget) ResolveMailbox(vivid.ActorRef) vivid.Mailbox { return t.box }

type observationReceiveContext struct{ *batchWriterContext }

func (*observationReceiveContext) Logger() log.Logger { return log.NewSilentLogger() }
func (*observationReceiveContext) Available() bool    { return false }

func TestObservationReader_ReceiveAdmissionAndBudgetRelease(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	writer, writerCtx, conn := newBatchWriterTest()
	writer.observation = observer
	m := testObservationMetadata()
	_, _, err = writer.writeEnvelop(writerCtx, &observedEnvelop{Envelop: batchEnvelop("business"), metadata: m})
	require.NoError(t, err)
	wire := bytes.Clone(conn.Bytes())
	box := &observationReceiveMailbox{}
	handler := NewActorSystemEnvelopHandler(&observationReceiveTarget{box: box}, nil, vivid.ActorSystemRemotingOptions{Observation: observer, ReceiveCapacity: 1, ReceiveActorCapacity: 1})
	ctx := &observationReceiveContext{batchWriterContext: writerCtx}
	reader := newEndpointReader(nil, 1, newSession("peer:1", "local:1", conn, sessionRoleInbound), writer.codec, handler, nil, 0, observer)
	read := func() {
		reader.reader = bufio.NewReader(bytes.NewReader(wire))
		reader.header = make([]byte, frameHeaderSize)
		reader.onReadFrame(ctx)
	}
	read()
	require.Len(t, box.messages, 1)
	require.Equal(t, m, envelopObservation(box.messages[0]))
	require.True(t, mailbox.IsReceived(box.messages[0]))
	read()
	require.Len(t, box.messages, 1, "重复接入受到同一接收额度限制")
	mailbox.ReleaseReceived(box.messages[0])
	read()
	require.Len(t, box.messages, 2)
	box.budgetBox.CloseReceive()
	var received, accepted, rejected bool
	for _, e := range observer.ReadEvents(observability.Query{}).Events {
		if e.Phase == observability.PhaseReceive && e.Context == m.context {
			received = true
		}
		if e.Phase == observability.PhaseAdmission && e.Outcome == observability.OutcomeOK {
			accepted = true
		}
		if e.Phase == observability.PhaseAdmission && e.Outcome == observability.OutcomeRejected {
			rejected = true
			require.Equal(t, observability.ReasonCapacity, e.Reason)
		}
	}
	require.True(t, received)
	require.True(t, accepted)
	require.True(t, rejected)
}

func TestObservationWriter_PartialWriteIsUnknown(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	writer, ctx, conn := newBatchWriterTest()
	writer.observation = observer
	conn.failAt = 1
	_, drop, err := writer.writeEnvelop(ctx, &observedEnvelop{Envelop: batchEnvelop("business"), metadata: testObservationMetadata()})
	require.Error(t, err)
	require.False(t, drop)
	events := observer.ReadEvents(observability.Query{}).Events
	require.Len(t, events, 2)
	require.Equal(t, observability.PhaseWrite, events[1].Phase)
	require.Equal(t, observability.OutcomeUnknown, events[1].Outcome)
	require.Equal(t, observability.ReasonTransport, events[1].Reason)
}
