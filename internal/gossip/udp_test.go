package gossip

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testUDPPacket() udpPacket {
	return udpPacket{kind: udpPing, source: "source", session: "source-session", target: "target", targetSession: "target-session",
		sequence: 3, probe: 8, digest: [32]byte{1}, changes: []udpChange{{id: "changed", revision: 9, status: endpoint.StatusUp}}}
}

func TestUDPPacketAuthenticationAndBounds(t *testing.T) {
	aead, err := newUDPCipher(bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	p := testUDPPacket()
	data, err := encodeUDPPacket(aead, "cluster", p)
	require.NoError(t, err)
	decoded, err := decodeUDPPacket(aead, "cluster", data)
	require.NoError(t, err)
	assert.Equal(t, p, decoded)
	_, err = decodeUDPPacket(aead, "another", data)
	require.Error(t, err)
	wrong, err := newUDPCipher(bytes.Repeat([]byte{8}, 32))
	require.NoError(t, err)
	_, err = decodeUDPPacket(wrong, "cluster", data)
	require.Error(t, err)
	for i := range data {
		changed := bytes.Clone(data)
		changed[i] ^= 1
		_, err = decodeUDPPacket(aead, "cluster", changed)
		require.Error(t, err, "任何字节变化都不能通过认证")
	}
	for n := range len(data) {
		_, err = decodeUDPPacket(aead, "cluster", data[:n])
		require.Error(t, err)
	}
	_, err = decodeUDPPacket(aead, "cluster", make([]byte, udpPacketLimit+1))
	require.Error(t, err)
	p.changes = make([]udpChange, udpChangeLimit+1)
	_, err = encodeUDPPacket(aead, "cluster", p)
	require.Error(t, err)
	p = testUDPPacket()
	p.source = string(bytes.Repeat([]byte{'x'}, 129))
	_, err = encodeUDPPacket(aead, "cluster", p)
	require.Error(t, err)
}

func TestUDPReplayWindow(t *testing.T) {
	var replay udpReplay
	for _, sequence := range []uint64{2, 1, 4, 3, 67, 66} {
		require.True(t, replay.accept(sequence))
	}
	for _, sequence := range []uint64{0, 1, 2, 3, 4, 67, 66} {
		require.False(t, replay.accept(sequence))
	}
	require.True(t, replay.accept(5), "窗口内未见过的乱序仍可接纳")
}

func TestUDPExchangeFairnessWithoutTCPObservation(t *testing.T) {
	r := newLocalReachability()
	var peers []vivid.ActorRef
	for i := range 23 {
		peers = append(peers, &tombstoneRef{address: fmt.Sprintf("peer-%d:10001", i)})
	}
	seen := make(map[string]bool)
	for range 8 {
		selected := r.selectPeers(append([]vivid.ActorRef(nil), peers...), 3, 3)
		for _, peer := range selected {
			seen[peer.GetAddress()] = true
			r.recordUDPExchange(peer)
		}
	}
	require.Len(t, seen, len(peers))
	require.Empty(t, r.pending, "UDP轮换不能创建TCP观察")
	require.Empty(t, r.observations, "UDP轮换不能确认TCP可达")
}

type udpTestSystem struct{ vivid.ActorSystem }

func (*udpTestSystem) Tell(vivid.ActorRef, vivid.Message) {}

func udpTestTransport(t *testing.T, info *endpoint.Information) *udpTransport {
	t.Helper()
	listener, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	address := listener.LocalAddr().String()
	require.NoError(t, listener.Close())
	transport, err := newUDPTransport(nil, "vivid-test", info, &vivid.ClusterGossipUDPOptions{Key: bytes.Repeat([]byte{7}, 32), BindAddress: address, AdvertiseAddress: address})
	require.NoError(t, err)
	transport.start(&udpTestSystem{}, info.ActorRef)
	t.Cleanup(transport.close)
	return transport
}

func takeUDP(t *testing.T, transport *udpTransport) udpDatagram {
	t.Helper()
	select {
	case data := <-transport.in:
		return data
	case <-time.After(time.Second):
		t.Fatal("UDP packet not received")
		return udpDatagram{}
	}
}

func TestUDPTransportRoundTripAndIndependentReachability(t *testing.T) {
	a, b, actx, bctx := newPongAckActors()
	a.opts.ObserveGossipTraffic, b.opts.ObserveGossipTraffic = true, true
	a.udp, b.udp = udpTestTransport(t, a.info), udpTestTransport(t, b.info)
	// UDP 声明只有经过已有可靠实例核实后才用于接受数据报。
	a.view.Members().Upsert(a.info)
	a.view.Members().Upsert(b.info)
	b.view.Members().Upsert(a.info)
	b.view.Members().Upsert(b.info)
	a.outboundView, b.outboundView = nil, nil
	a.membershipHistory().addresses[b.info.ActorRef.GetAddress()] = b.info.ID()
	b.membershipHistory().addresses[a.info.ActorRef.GetAddress()] = a.info.ID()
	ping := a.prepareExchange(b.info.ActorRef, "CYCLE_SYNC")
	now := time.Now()
	require.False(t, a.sendUDPExchange(actx, b.info.ActorRef, ping, now), "首次仍走可靠探测")
	data := takeUDP(t, b.udp)
	b.onUDP(bctx, data, now)
	response := takeUDP(t, a.udp)
	a.onUDP(actx, response, now)
	require.Equal(t, now, a.udp.peers[b.info.ID()].lastAck)
	require.Len(t, a.traffic.records, 2, "真实 UDP 请求和应答均有本地观测")
	require.Len(t, b.traffic.records, 2)
	for key, record := range a.traffic.records {
		require.Equal(t, "udp", key.transport)
		require.Equal(t, uint64(1), record.Count)
	}
	require.Equal(t, vivid.ClusterReachabilityUnknown, a.reachability.state(b.info.ID()), "UDP 成功不能证明 TCP 可达")
	// 可靠通道验证可达后，稳定期可以省略一次 TCP 交换。
	a.reachability.observe(b.info.ID(), vivid.ClusterReachabilityReachable, now, time.Second)
	require.True(t, a.sendUDPExchange(actx, b.info.ActorRef, ping, now.Add(100*time.Millisecond)))
	require.False(t, a.sendUDPExchange(actx, b.info.ActorRef, ping, now.Add(time.Second)), "至少每秒复核可靠通道")
	before := a.udp.peers[b.info.ID()].replay
	a.onUDP(actx, response, now.Add(time.Millisecond))
	assert.Equal(t, before, a.udp.peers[b.info.ID()].replay, "重复数据报不能续期")
	response.packet.sequence++
	response.packet.targetSession = "previous-start"
	a.onUDP(actx, response, now)
	assert.Equal(t, before, a.udp.peers[b.info.ID()].replay, "旧启动会话不能占用重放窗口")
	response.packet.targetSession = a.info.UDPSession
	response.from = netip.MustParseAddrPort("127.0.0.1:1")
	a.onUDP(actx, response, now)
	assert.Equal(t, before, a.udp.peers[b.info.ID()].replay, "源地址不匹配不能更新窗口")
	a.udp.peers[b.info.ID()].lastAck = now.Add(-a.opts.ProbeTimeout)
	require.False(t, a.sendUDPExchange(actx, b.info.ActorRef, ping, now.Add(100*time.Millisecond)), "UDP 超时继续可靠交换")
}

func TestUDPBoundedQueuesAndShutdown(t *testing.T) {
	a, b, _, _ := newPongAckActors()
	u := udpTestTransport(t, a.info)
	// 不启动 writer 的独立发送入口，用于确定性填满额度。
	frozen := &udpTransport{aead: u.aead, session: u.session, cluster: u.cluster, out: make(chan udpWrite, udpQueueLimit), done: make(chan struct{})}
	b.info.UDPAddress = u.conn.LocalAddr().String()
	b.info.UDPSession = a.info.UDPSession
	p := a.udpPacket(udpPing, b.info, 1, [32]byte{}, nil)
	for range udpQueueLimit {
		require.True(t, frozen.send(b.info, p))
	}
	require.False(t, frozen.send(b.info, p))
	require.Len(t, frozen.out, udpQueueLimit)
	frozen.sequence = 1 << 32
	require.False(t, frozen.send(b.info, p), "随机 nonce 使用预算耗尽后拒绝 UDP")
	u.close()
	u.close()
	require.False(t, u.send(b.info, p))
}

func FuzzUDPPacket(f *testing.F) {
	aead, err := newUDPCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		f.Fatal(err)
	}
	data, err := encodeUDPPacket(aead, "test", testUDPPacket())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data)
	f.Add([]byte{1, 2, 3})
	f.Fuzz(func(t *testing.T, input []byte) { _, _ = decodeUDPPacket(aead, "test", input) })
}

func BenchmarkUDPAuthenticatedPacket(b *testing.B) {
	aead, err := newUDPCipher(bytes.Repeat([]byte{7}, 32))
	require.NoError(b, err)
	p := testUDPPacket()
	b.ReportAllocs()
	for b.Loop() {
		data, err := encodeUDPPacket(aead, "test", p)
		if err != nil {
			b.Fatal(err)
		}
		if _, err = decodeUDPPacket(aead, "test", data); err != nil {
			b.Fatal(err)
		}
	}
}
