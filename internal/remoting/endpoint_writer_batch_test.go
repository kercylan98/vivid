package remoting

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

type batchWriterContext struct {
	vivid.ActorContext
	notices []vivid.Message
	metrics metrics.Metrics
}

func (c *batchWriterContext) Tell(_ vivid.ActorRef, message vivid.Message) {
	c.notices = append(c.notices, message)
}
func (*batchWriterContext) Ref() vivid.ActorRef        { return nil }
func (c *batchWriterContext) Metrics() metrics.Metrics { return c.metrics }

type batchWriterConn struct {
	net.Conn
	bytes.Buffer
	writes int
	failAt int
}

func (c *batchWriterConn) Read(data []byte) (int, error) { return c.Buffer.Read(data) }

func (c *batchWriterConn) Write(data []byte) (int, error) {
	c.writes++
	if c.failAt == c.writes {
		// 模拟一个已写出部分帧头的未知结果，不能把本条算成完整前缀。
		_, _ = c.Buffer.Write(data[:min(3, len(data))])
		return min(3, len(data)), io.ErrUnexpectedEOF
	}
	return c.Buffer.Write(data)
}

func newBatchWriterTest() (*endpointWriter, *batchWriterContext, *batchWriterConn) {
	conn := &batchWriterConn{}
	writer := newEndpointWriter(7, newSession("peer:1", "local:1", conn, sessionRoleOutbound), serialization.NewVividCodec(budgetExternalCodec{}), nil)
	ctx := &batchWriterContext{metrics: metrics.NewDefaultMetrics()}
	return writer, ctx, conn
}

func batchEnvelop(message string) vivid.Envelop {
	return &admissionTestEnvelop{receiver: &admissionTestRef{address: "peer:1"}, message: message}
}

func TestEndpointWriterBatch_OrderedBoundedAndImmediate(t *testing.T) {
	for _, count := range []int{1, endpointWriteBatchCount + 5} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			writer, ctx, conn := newBatchWriterTest()
			items := make([]vivid.Envelop, count)
			for i := range items {
				items[i] = batchEnvelop(fmt.Sprint(i))
			}
			writer.onSend(ctx, endpointWriterSend{envelops: items})
			require.Len(t, ctx.notices, 1, "单条立即完成，积压只返回一次有界前缀回执")
			ack := ctx.notices[0].(endpointWriterAck)
			require.Equal(t, min(count, endpointWriteBatchCount), ack.count)
			require.EqualValues(t, 7, ack.associationID)
			reader := bytes.NewReader(conn.Bytes())
			for i := 0; i < ack.count; i++ {
				frame, err := ReadFrame(reader, nil, FrameReadLimits{MaxDataLen: maxFrameDataLen})
				require.NoError(t, err)
				_, _, _, message, err := decodeEnvelop(writer.codec, frame.Data)
				require.NoError(t, err)
				require.Equal(t, fmt.Sprint(i), message)
			}
			require.Zero(t, reader.Len())
			require.EqualValues(t, ack.count, ctx.metrics.Snapshot().CounterOrZero(metrics.RemotingEnvelopSentTotalCounter))
			require.EqualValues(t, conn.Len(), ctx.metrics.Snapshot().CounterOrZero(metrics.RemotingBytesSentTotalCounter))
		})
	}
}

func TestEndpointWriterBatch_ByteBoundary(t *testing.T) {
	writer, ctx, conn := newBatchWriterTest()
	large := batchEnvelop(strings.Repeat("a", endpointWriteBatchBytes+1))
	writer.onSend(ctx, endpointWriterSend{envelops: []vivid.Envelop{large, batchEnvelop("next")}})
	require.Len(t, ctx.notices, 1)
	require.Equal(t, 1, ctx.notices[0].(endpointWriterAck).count)
	require.Equal(t, 1, conn.writes, "字节阈值只在完整帧边界停止，不额外编码后续消息")
}

func TestEndpointWriterBatch_FailurePreservesCompletedPrefix(t *testing.T) {
	for _, mode := range []string{"encoding", "writing", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			writer, ctx, conn := newBatchWriterTest()
			items := []vivid.Envelop{batchEnvelop("first"), batchEnvelop("second"), batchEnvelop("third")}
			if mode == "writing" {
				conn.failAt = 2
			} else if mode == "oversized" {
				items[1] = batchEnvelop(strings.Repeat("a", maxFrameDataLen))
			} else {
				codec := serialization.NewVividCodec(nil)
				require.NoError(t, codec.RegisterMessageWithEncoderAndDecoder("TEST", "string", "", serialization.MessageEncoderFN(func(w *serialization.Writer, message any) error {
					if message == "second" {
						return errors.New("invalid second")
					}
					w.WriteString(message.(string))
					return w.Err()
				}), nil))
				writer.codec = codec
			}
			writer.onSend(ctx, endpointWriterSend{envelops: items})
			require.Len(t, ctx.notices, 1)
			failure := ctx.notices[0].(endpointWriterFailed)
			require.Equal(t, 1, failure.completed)
			require.Equal(t, mode != "writing", failure.dropCurrent)
			require.Error(t, failure.err)
			require.EqualValues(t, 1, ctx.metrics.Snapshot().CounterOrZero(metrics.RemotingEnvelopSentTotalCounter))
		})
	}
}

func TestEndpointOutboundBuffer_BatchDoesNotAliasQueue(t *testing.T) {
	buffer := newEndpointOutboundBuffer(endpointBufferPolicy{maxPendingEnvelops: 100})
	for range endpointWriteBatchCount + 5 {
		require.NoError(t, buffer.Push(batchEnvelop("value")))
	}
	batch := buffer.Batch()
	require.Len(t, batch, endpointWriteBatchCount)
	first := batch[0]
	require.Same(t, first, buffer.Pop())
	require.Same(t, first, batch[0], "端点清理队列不能改写 writer 正在读取的批次")
	batch[1] = nil
	require.NotNil(t, buffer.Peek())
}

func TestEndpointWriterBatch_StopRetainsOnlyActiveEncoding(t *testing.T) {
	writer, _, conn := newBatchWriterTest()
	entered, resume, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(resume) })
	codec := serialization.NewVividCodec(nil)
	require.NoError(t, codec.RegisterMessageWithEncoderAndDecoder("TEST", "string", "", serialization.MessageEncoderFN(func(w *serialization.Writer, message any) error {
		if message == "second" {
			close(entered)
			<-resume
			return errors.New("encoding canceled")
		}
		w.WriteString(message.(string))
		return w.Err()
	}), nil))
	writer.codec = codec
	admission := NewOutboundAdmission(vivid.NewActorSystemRemotingOptions(), nil, nil)
	completed := make(chan string, 6)
	items := make([]vivid.Envelop, 3)
	for i, label := range []string{"first", "second", "third"} {
		pending, err := admission.reserve(NewOwnedEnvelop(batchEnvelop(label), func(written bool) {
			if written {
				completed <- "unexpected success"
			} else {
				completed <- label
			}
		}))
		require.NoError(t, err)
		items[i] = pending
	}
	ctx := &ownedWriterContext{notices: make(chan vivid.Message, 1)}
	// 此测试只需成功第一条的指标，后续在第二条编码内暂停。
	batchCtx := &batchWriterOwnedContext{ownedWriterContext: ctx, metrics: metrics.NewDefaultMetrics()}
	go func() { defer close(ended); writer.onSend(batchCtx, endpointWriterSend{envelops: items}) }()
	<-entered
	admission.Stop()
	first, third := <-completed, <-completed
	require.ElementsMatch(t, []string{"first", "third"}, []string{first, third})
	require.Empty(t, completed, "正在编码的第二条必须等 writer 退出读取后释放")
	release.Do(func() { close(resume) })
	<-ended
	require.Equal(t, "second", <-completed)
	failure := (<-ctx.notices).(endpointWriterFailed)
	require.Equal(t, 1, failure.completed)
	require.True(t, failure.dropCurrent)
	require.Equal(t, 1, conn.writes)
	require.Empty(t, admission.pending)
	require.Empty(t, admission.addresses)
	for _, envelop := range items {
		completeOutboundEnvelop(envelop)
		failOutboundEnvelop(nil, envelop)
	}
	require.Empty(t, completed, "迟到回执和停止清理不能重复归还 owned 资源")
}

type batchWriterOwnedContext struct {
	*ownedWriterContext
	metrics metrics.Metrics
}

func (c *batchWriterOwnedContext) Metrics() metrics.Metrics { return c.metrics }
