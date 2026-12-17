package remoting

import (
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/kercylan98/vivid/pkg/metrics"
)

var (
	_ vivid.Actor = (*endpointWriter)(nil)
)

type endpointWriterSend struct {
	envelop  vivid.Envelop
	envelops []vivid.Envelop
}

type endpointWriterAck struct {
	associationID uint64
	writer        vivid.ActorRef
	count         int
}

type endpointWriterFailed struct {
	associationID uint64
	writer        vivid.ActorRef
	err           error
	dropCurrent   bool
	completed     int // 已处理前缀包含跳过的失效项；失败帧仍可能部分到达远端。
}

func newEndpointWriter(associationID uint64, session *session, codec *serialization.VividCodec, parentRef vivid.ActorRef) *endpointWriter {
	return &endpointWriter{
		associationID: associationID,
		session:       session,
		codec:         codec,
		parentRef:     parentRef,
	}
}

type endpointWriter struct {
	associationID uint64
	session       *session
	codec         *serialization.VividCodec
	parentRef     vivid.ActorRef
}

func (e *endpointWriter) OnReceive(ctx vivid.ActorContext) {
	switch msg := ctx.Message().(type) {
	case endpointWriterSend:
		e.onSend(ctx, msg)
	}
}

func (e *endpointWriter) onSend(ctx vivid.ActorContext, message endpointWriterSend) {
	items := message.envelops
	if len(items) == 0 && message.envelop != nil {
		items = []vivid.Envelop{message.envelop}
	}
	if len(items) == 0 {
		return
	}
	completed, bytes := 0, 0
	for _, envelop := range items {
		if completed >= endpointWriteBatchCount || bytes >= endpointWriteBatchBytes {
			break
		}
		size, drop, err := e.writeEnvelop(ctx, envelop)
		if err != nil {
			ctx.Tell(e.parentRef, endpointWriterFailed{
				associationID: e.associationID,
				writer:        ctx.Ref(), err: err, dropCurrent: drop, completed: completed,
			})
			return
		}
		completed++
		bytes += size
	}
	// 不等待凑批；一次完成通知归还已写出的前缀，父端点以连接代次隔离迟到结果。
	ctx.Tell(e.parentRef, endpointWriterAck{associationID: e.associationID, writer: ctx.Ref(), count: completed})
}

const (
	endpointWriteBatchCount = 32
	endpointWriteBatchBytes = 64 * 1024
)

// writeEnvelop 不并存多份编码负载，单次排空达到字节预算后在完整帧边界让出。
// 未知写入仍交给端点现有断线策略；本地成功不代表远端业务确认。
func (e *endpointWriter) writeEnvelop(ctx vivid.ActorContext, envelop vivid.Envelop) (int, bool, error) {
	if !beginOutboundWrite(envelop) {
		return 0, false, nil
	}
	defer endOutboundWrite(envelop)
	data, err := encodeEnvelop(e.codec, envelop)
	if err != nil {
		return 0, true, err
	}
	if len(data) > maxFrameDataLen {
		return 0, true, errFrameTooLarge
	}
	if err := e.session.WriteFrame(NewDataFrame(data)); err != nil {
		return 0, false, err
	}
	size := frameHeaderSize + len(data)
	ctx.Metrics().Counter(metrics.RemotingBytesSentTotalCounter).Add(uint64(size))
	ctx.Metrics().Counter(metrics.RemotingEnvelopSentTotalCounter).Inc()
	ctx.Metrics().Histogram(metrics.RemotingEnvelopSizeBytesHistogram).Observe(float64(len(data)))
	return size, false, nil
}
