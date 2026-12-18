package remoting

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

type inboundHandoffContext struct {
	*retryTestContext
	target        *endpoint
	targetContext *retryTestContext
}

func (c *inboundHandoffContext) Tell(_ vivid.ActorRef, message vivid.Message) {
	if attached, ok := message.(endpointAttachSession); ok {
		c.target.onAttachSession(c.targetContext, attached)
	}
}

func TestInboundAdmission_ReadHandoffRetainsPermitUntilConfirmation(t *testing.T) {
	manager := newEndpointManager()
	defer manager.Stop()
	var notified atomic.Int32
	manager.setInboundNotify(func() {
		// 唤醒允许重入管理器，不得在额度锁内执行。
		manager.Stopped()
		notified.Add(1)
	})
	a := &acceptor{endpointManager: manager, advertiseAddr: "local:1234", pendingHandshakes: make(map[uint64]*pendingConnection)}
	var responses sync.WaitGroup
	var held []*pendingConnection
	var peers []net.Conn
	defer func() {
		for _, peer := range peers {
			_ = peer.Close()
		}
		responses.Wait()
	}()
	for i := range maxPendingHandshakes {
		pending := manager.newInboundConnection()
		require.NotNil(t, pending)
		conn, peer := net.Pipe()
		peers = append(peers, peer)
		blocked := &blockedWriteConn{Conn: conn, started: make(chan struct{})}
		require.True(t, pending.attach(blocked))
		address := fmt.Sprintf("peer-%d:1234", i)
		sent := make(chan error, 1)
		go func() { sent <- (&Handshake{AdvertiseAddr: address, Channels: 4}).Send(peer) }()
		request, err := a.doHandshake(blocked)
		require.NoError(t, err)
		require.NoError(t, <-sent)
		endpointContext := &retryTestContext{ref: &retryTestRef{}, scheduler: &retryTestScheduler{}}
		e := newEndpoint(nil, address, manager, nil, nil, "local:1234", endpointBufferPolicy{}, endpointRetryPolicy{}, endpointAssociationPolicy{channels: 4})
		ctx := &inboundHandoffContext{retryTestContext: &retryTestContext{ref: &retryTestRef{}}, target: e, targetContext: endpointContext}
		manager.endpoints[address] = endpointRegistration{ref: endpointContext.ref}
		a.pendingHandshakes[uint64(i+1)] = pending
		a.onHandshakeCompleted(ctx, &acceptHandshakeCompleted{seq: uint64(i + 1), conn: blocked, peerAddr: request.AdvertiseAddr, channel: request.Channel}, nil)
		require.Empty(t, a.pendingHandshakes, "初始握手读完并交给端点，不得归还入站名额")
		require.Len(t, endpointContext.tasks, 1)
		response := endpointContext.tasks[0]
		responses.Add(1)
		go func() { defer responses.Done(); _, _ = response.Run() }()
		select {
		case <-blocked.started:
		case <-time.After(time.Second):
			t.Fatal("握手响应未进入写入")
		}
		held = append(held, pending)
	}
	require.Equal(t, maxPendingHandshakes, manager.inboundCount)
	require.Len(t, manager.pending, maxPendingHandshakes)
	require.Nil(t, manager.newInboundConnection(), "64条合法握手已读完但尚未确认，不得继续接入")
	require.Zero(t, notified.Load())
	// 保留原任务直到响应结束或超时；计时器关闭候选后须自动唤醒接入。
	held[0].startTimeout(time.Millisecond)
	require.Eventually(t, func() bool { return notified.Load() == 1 }, time.Second, time.Millisecond)
	replacement := manager.newInboundConnection()
	require.NotNil(t, replacement, "候选超时自动归还名额，不依赖结果消息处理")
	require.Nil(t, manager.newInboundConnection())
	require.False(t, held[0].release(), "旧候选迟到完成不得归还替代候选的名额")
	manager.Stop()
	require.Zero(t, manager.inboundCount)
	require.Empty(t, manager.pending)
	require.EqualValues(t, 1, notified.Load(), "停止后不再唤醒接入")
	require.Nil(t, manager.newInboundConnection())
}

func TestInboundAdmission_AcceptWaitAndReleaseReuse(t *testing.T) {
	manager := newEndpointManager()
	defer manager.Stop()
	var wake atomic.Int32
	manager.setInboundNotify(func() { wake.Add(1) })
	var candidates []*pendingConnection
	for range maxPendingHandshakes {
		candidates = append(candidates, manager.newInboundConnection())
	}
	require.Nil(t, manager.newInboundConnection(), "Accept等待也要占用候选名额")
	require.True(t, candidates[0].release())
	require.EqualValues(t, 1, wake.Load())
	replacement := manager.newInboundConnection()
	require.NotNil(t, replacement)
	require.False(t, candidates[0].release())
	require.Equal(t, maxPendingHandshakes, manager.inboundCount)
	manager.Stop()
	require.Zero(t, manager.inboundCount)
	require.EqualValues(t, 1, wake.Load())
}
