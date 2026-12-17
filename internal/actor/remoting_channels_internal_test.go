package actor

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

func transportTestChannel(sender, receiver vivid.ActorRef) uint8 {
	hash := uint64(14695981039346656037)
	for _, part := range []string{sender.GetPath(), "\x00", receiver.GetPath()} {
		for i := range len(part) {
			hash = (hash ^ uint64(part[i])) * 1099511628211
		}
	}
	hash ^= hash >> 33
	hash *= 0xff51afd7ed558ccd
	hash ^= hash >> 33
	hash *= 0xc4ceb9fe1a85ec53
	hash ^= hash >> 33
	return uint8(hash % 4)
}

// blockedTransportProxy 在真实 TCP 握手后停止读取指定通道；其余通道继续双向转发。
func blockedTransportProxy(t *testing.T, backend string, blocked uint8) (string, <-chan struct{}, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	entered, released := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	connections := make(map[net.Conn]bool)
	release := func() { once.Do(func() { close(released) }) }
	t.Cleanup(func() {
		release()
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for conn := range connections {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections[conn] = true
			mu.Unlock()
			go func() {
				defer conn.Close()
				peer, err := net.DialTimeout("tcp", backend, time.Second)
				if err != nil {
					return
				}
				defer peer.Close()
				mu.Lock()
				connections[peer] = true
				mu.Unlock()
				defer func() { mu.Lock(); delete(connections, conn); delete(connections, peer); mu.Unlock() }()
				request, err := remoting.ReadFrame(conn, nil, remoting.FrameReadLimits{MaxControlLen: 32, MaxDataLen: 1024})
				if err != nil {
					return
				}
				if _, err = request.WriteTo(peer); err != nil {
					return
				}
				response, err := remoting.ReadFrame(peer, nil, remoting.FrameReadLimits{MaxControlLen: 32, MaxDataLen: 1024})
				if err != nil {
					return
				}
				if _, err = response.WriteTo(conn); err != nil {
					return
				}
				go func() { _, _ = io.Copy(conn, peer); _ = conn.Close() }()
				if len(request.ControlData) == 3 && request.ControlData[1] == blocked {
					select {
					case entered <- struct{}{}:
					default:
					}
					<-released
				}
				_, _ = io.Copy(peer, conn)
			}()
		}
	}()
	return listener.Addr().String(), entered, release
}

func TestSystem_RemotingChannels_BlockingTCPAndControlIsolation(t *testing.T) {
	source := newOwnedSystem(t, nil, vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemRemotingOption(
		vivid.WithActorSystemRemotingMaxPendingEnvelops(16), vivid.WithActorSystemRemotingMaxTotalPendingEnvelops(32)))
	backend := admissionSystemAddress(t)
	// 固定目标路径，再由相同路径对计算需阻塞的业务通道。
	placeholder, err := source.CreateRef(backend, "/blocked")
	require.NoError(t, err)
	address, entered, release := blockedTransportProxy(t, backend, transportTestChannel(source.Ref(), placeholder))
	peer := newOwnedSystem(t, nil, vivid.WithActorSystemRemoting(backend, address))
	packets := make(chan int, 16)
	blocked, err := peer.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if packet, ok := ctx.Message().(*ownedPayload); ok {
			packets <- len(packet.Data)
		}
	}), vivid.WithActorName("blocked"))
	require.NoError(t, err)
	var other vivid.ActorRef
	for _, name := range []string{"free-a", "free-b", "free-c", "free-d"} {
		candidate, err := peer.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
			if packet, ok := ctx.Message().(*ownedPayload); ok {
				ctx.Reply(packet)
			}
		}), vivid.WithActorName(name))
		require.NoError(t, err)
		if transportTestChannel(source.Ref(), blocked) != transportTestChannel(source.Ref(), candidate) {
			other = candidate
			break
		}
	}
	require.NotNil(t, other)
	payload := &ownedPayload{Data: bytes.Repeat([]byte{1}, 1<<20)}
	for range 12 {
		source.Tell(blocked, payload)
	}
	receiveRetryResult(t, entered)
	result, err := source.Ask(other, &ownedPayload{Data: []byte("free")}, 2*time.Second).Result()
	require.NoError(t, err, "一个业务 TCP 不读取，其他流仍须经过另一物理连接推进")
	require.Equal(t, []byte("free"), result.(*ownedPayload).Data)
	// 等待写入真实阻塞，端点积压必须仍存在，而不是仅在目标业务回调阻塞。
	require.Eventually(t, func() bool { return source.Metrics().Snapshot().GaugeOrZero(metrics.RemotingPendingEnvelopsGauge) > 0 }, time.Second, time.Millisecond)
	// 暂停业务入口，独立控制入口仍应完成真实远程 Probe 往返。
	value, _ := source.actorContexts.Load(source.remotingRef.GetPath())
	business := value.(*Context)
	business.mailbox.Pause()
	defer business.mailbox.Resume()
	probe, err := source.Probe(blocked, 2*time.Second).Result()
	require.NoError(t, err)
	require.True(t, probe.Available)
	require.Empty(t, packets, "阻塞通道尚未转发业务帧")
	business.mailbox.Resume()
	release()
	for range 12 {
		require.Equal(t, 1<<20, receiveRetryResult(t, packets))
	}
	require.Eventually(t, func() bool { return source.Metrics().Snapshot().GaugeOrZero(metrics.RemotingPendingEnvelopsGauge) == 0 }, time.Second, time.Millisecond)
}

func TestSystem_RemotingChannels_SequentialFlowAndSimultaneousDial(t *testing.T) {
	left := newOwnedSystem(t, nil, vivid.WithActorSystemEnableMetrics(true))
	right := newOwnedSystem(t, nil, vivid.WithActorSystemEnableMetrics(true))
	var refs [2][4]vivid.ActorRef
	var observations [2][4]chan byte
	for i, system := range []*System{left, right} {
		for lane := range 4 {
			observations[i][lane] = make(chan byte, 512)
			for suffix := range 100 {
				name := fmt.Sprintf("ordered-%d-%d", lane, suffix)
				candidate, err := system.CreateRef(system.Ref().GetAddress(), "/"+name)
				require.NoError(t, err)
				if transportTestChannel(system.Ref(), candidate) != uint8(lane) {
					continue
				}
				refs[i][lane], err = system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
					if packet, ok := ctx.Message().(*ownedPayload); ok {
						observations[i][lane] <- packet.Data[0]
					}
				}), vivid.WithActorName(name))
				require.NoError(t, err)
				break
			}
			require.NotNil(t, refs[i][lane])
		}
	}
	start, done := make(chan struct{}), make(chan struct{}, 2)
	for i, system := range []*System{left, right} {
		go func() {
			<-start
			for sequence := range 128 {
				for lane := range 4 {
					system.Tell(refs[1-i][lane], &ownedPayload{Data: []byte{byte(sequence)}})
				}
			}
			done <- struct{}{}
		}()
	}
	close(start)
	for range 2 {
		receiveRetryResult(t, done)
	}
	for _, group := range observations {
		for _, received := range group {
			for sequence := range 128 {
				require.Equal(t, byte(sequence), receiveRetryResult(t, received))
			}
		}
	}
	for _, system := range []*System{left, right} {
		require.Eventually(t, func() bool {
			return system.Metrics().Snapshot().GaugeOrZero(metrics.RemotingOutboundEndpointsGauge) == 4
		}, time.Second, time.Millisecond, "四个通道分别仲裁同时建连，不保留重复端点")
	}
}
