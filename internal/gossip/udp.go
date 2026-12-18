package gossip

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/kercylan98/vivid/internal/gossip/versionvector"
	"github.com/kercylan98/vivid/pkg/metrics"
)

const udpQueueLimit = 64

type udpReady struct{ transport *udpTransport }
type udpDatagram struct {
	packet udpPacket
	from   netip.AddrPort
}
type udpWrite struct {
	data []byte
	to   netip.AddrPort
}

type udpPeer struct {
	replay           udpReplay
	lastTCP, lastAck time.Time
	probe            uint64
	deadline         time.Time
}

// udpTransport 的网络循环只访问有界队列，成员、重放窗口及应答归因均在 Actor 内处理。
type udpTransport struct {
	conn                 *net.UDPConn
	aead                 cipher.AEAD
	cluster              string
	key                  []byte
	session              []byte
	sequence             uint64 // 仅在 Actor 中递增，不复用；随机 GCM nonce 独立于此序号
	peers                map[string]*udpPeer
	in                   chan udpDatagram
	out                  chan udpWrite
	done                 chan struct{}
	startOnce, closeOnce sync.Once
	wg                   sync.WaitGroup
	notified             atomic.Bool
	dropped              atomic.Uint64
	notify               func()
	metrics              metrics.Metrics
}

func newUDPTransport(ctx vivid.PrelaunchContext, cluster string, info *endpoint.Information, options *vivid.ClusterGossipUDPOptions) (*udpTransport, error) {
	advertise := options.AdvertiseAddress
	if advertise == "" {
		advertise = info.ActorRef.GetAddress()
	}
	address, err := netip.ParseAddrPort(advertise)
	if err != nil || address.Port() == 0 || address.Addr().IsUnspecified() || address.Addr().IsMulticast() {
		return nil, vivid.ErrorIllegalArgument.WithMessage("gossip UDP advertisement requires a unicast IP literal and port")
	}
	bind := options.BindAddress
	if bind == "" {
		ip := netip.IPv4Unspecified()
		if address.Addr().Is6() {
			ip = netip.IPv6Unspecified()
		}
		bind = netip.AddrPortFrom(ip, address.Port()).String()
	}
	bindAddress, err := netip.ParseAddrPort(bind)
	if err != nil {
		return nil, vivid.ErrorIllegalArgument.WithMessage("gossip UDP bind requires an IP literal and port")
	}
	var session [16]byte
	if _, err := rand.Read(session[:]); err != nil {
		return nil, err
	}
	aead, err := udpSessionCipher(options.Key, session[:], cluster)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(bindAddress))
	if err != nil {
		return nil, err
	}
	info.UDPAddress, info.UDPSession = address.String(), hex.EncodeToString(session[:])
	u := &udpTransport{conn: conn, aead: aead, cluster: cluster, key: append([]byte(nil), options.Key...), session: append([]byte(nil), session[:]...), peers: make(map[string]*udpPeer),
		in: make(chan udpDatagram, udpQueueLimit), out: make(chan udpWrite, udpQueueLimit), done: make(chan struct{})}
	if ctx != nil {
		if provider, ok := ctx.System().(vivid.MetricsProvider); ok && provider.IsMetricsEnabled() {
			u.metrics = provider.Metrics()
		}
	}
	return u, nil
}

// 每次启动派生独立发送密钥，避免多个节点共享 GCM 随机 nonce 的消息预算。
func udpSessionCipher(key, session []byte, cluster string) (cipher.AEAD, error) {
	derived, err := hkdf.Key(sha256.New, key, session, "vivid-gossip-udp-v1:"+cluster, 32)
	if err != nil {
		return nil, err
	}
	return newUDPCipher(derived)
}

func (u *udpTransport) start(system vivid.ActorSystem, ref vivid.ActorRef) {
	u.startOnce.Do(func() {
		u.notify = func() { system.Tell(ref, udpReady{transport: u}) }
		u.wg.Add(2)
		go u.readLoop()
		go u.writeLoop()
	})
}

func (u *udpTransport) close() {
	u.closeOnce.Do(func() { close(u.done); _ = u.conn.Close() })
	u.wg.Wait()
}

func (u *udpTransport) forget(id string) { delete(u.peers, id) }

func (u *udpTransport) readLoop() {
	defer u.wg.Done()
	var buffer [udpPacketLimit + 1]byte
	// 单个入口在认证前限速，不按未知源创建登记或 goroutine。
	window, received := time.Now(), 0
	for {
		n, from, err := u.conn.ReadFromUDPAddrPort(buffer[:])
		if err != nil {
			return
		}
		u.count(metrics.GossipUDPReceivedBytesTotalCounter, uint64(n))
		u.count(metrics.GossipUDPReceivedTotalCounter, 1)
		now := time.Now()
		if now.Sub(window) >= time.Second {
			window, received = now, 0
		}
		received++
		if received > 4096 || n > udpPacketLimit || n < 16 {
			u.dropped.Add(1)
			continue
		}
		aead, err := udpSessionCipher(u.key, buffer[:16], u.cluster)
		if err != nil {
			u.dropped.Add(1)
			continue
		}
		packet, err := decodeUDPPacket(aead, u.cluster, buffer[16:n])
		if err != nil || packet.session != hex.EncodeToString(buffer[:16]) {
			u.dropped.Add(1)
			continue
		}
		select {
		case u.in <- udpDatagram{packet: packet, from: netip.AddrPortFrom(from.Addr().Unmap(), from.Port())}:
			if u.notified.CompareAndSwap(false, true) {
				u.notify()
			}
		case <-u.done:
			return
		default:
			u.dropped.Add(1)
		}
	}
}

func (u *udpTransport) writeLoop() {
	defer u.wg.Done()
	for {
		select {
		case <-u.done:
			return
		case write := <-u.out:
			_ = u.conn.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
			n, err := u.conn.WriteToUDPAddrPort(write.data, write.to)
			if err != nil {
				u.dropped.Add(1)
			} else {
				u.count(metrics.GossipUDPSentBytesTotalCounter, uint64(n))
				u.count(metrics.GossipUDPSentTotalCounter, 1)
			}
		}
	}
}

func (u *udpTransport) count(name string, amount uint64) {
	if u.metrics != nil {
		u.metrics.Counter(name).Add(amount)
	}
}

func (u *udpTransport) send(info *endpoint.Information, packet udpPacket) bool {
	// 单次启动耗尽随机 nonce 的安全预算后回退可靠路径，不继续使用该会话密钥。
	if u.sequence >= 1<<32 {
		return false
	}
	u.sequence++
	packet.sequence = u.sequence
	to, err := netip.ParseAddrPort(info.UDPAddress)
	if err != nil {
		return false
	}
	data, err := encodeUDPPacket(u.aead, u.cluster, packet)
	if err != nil {
		return false
	}
	if len(data)+len(u.session) > udpPacketLimit {
		return false
	}
	data = append(append(make([]byte, 0, len(data)+len(u.session)), u.session...), data...)
	select {
	case <-u.done:
		return false
	default:
	}
	select {
	case u.out <- udpWrite{data: data, to: to}:
		return true
	default:
		u.dropped.Add(1)
		return false
	}
}

func validUDPInformation(info *endpoint.Information) bool {
	if info.UDPAddress == "" && info.UDPSession == "" {
		return true
	}
	address, err := netip.ParseAddrPort(info.UDPAddress)
	if err != nil || address.String() != info.UDPAddress || address.Port() == 0 || address.Addr().IsUnspecified() || address.Addr().IsMulticast() {
		return false
	}
	session, err := hex.DecodeString(info.UDPSession)
	return err == nil && len(session) == 16 && hex.EncodeToString(session) == info.UDPSession
}

func (a *Actor) count(name string, amount uint64) {
	if a.metrics != nil && amount != 0 {
		a.metrics.Counter(name).Add(amount)
	}
}

func (a *Actor) udpChanges(ping *gossipmessages.Ping) []udpChange {
	var changes []udpChange
	for _, change := range ping.Changes {
		if len(changes) == udpChangeLimit {
			break
		}
		changes = append(changes, udpChange{id: change.Info.ID(), revision: change.Revision, status: change.Info.Status})
	}
	return changes
}

func (a *Actor) udpPacket(kind byte, info *endpoint.Information, probe uint64, digest [32]byte, changes []udpChange) udpPacket {
	return udpPacket{kind: kind, source: a.info.ID(), session: a.info.UDPSession, target: info.ID(),
		targetSession: info.UDPSession, probe: probe, digest: digest, changes: changes}
}

// recordUDPExchange 只推进候选轮换，不创建或确认 TCP 探测。
func (r *localReachability) recordUDPExchange(peer vivid.ActorRef) {
	r.sequence++
	if r.sequence == 0 {
		r.sequence++
	}
	address := peer.GetAddress()
	attempt := r.attempts[address]
	attempt.sequence, attempt.round = r.sequence, r.scheduleRound
	r.attempts[address] = attempt
	if r.dataCenters != nil {
		if group := r.dataCenters.groups[r.dataCenters.addresses[address]]; group != nil {
			group.sequence = r.sequence
		}
	}
}

// sendUDPExchange 只省略部分稳定期可靠交换；至少每秒保留一次 TCP 直接观察。
// UDP 的成功从不更新公开 Reachability，也不授予 Raft 或虚拟 Actor 接管资格。
func (a *Actor) sendUDPExchange(_ vivid.ActorContext, peer vivid.ActorRef, ping *gossipmessages.Ping, now time.Time) bool {
	id := a.membershipHistory().addresses[peer.GetAddress()]
	info := a.view.Members().Get(id)
	if info == nil || info.UDPAddress == "" || !observableMember(info.Status) || ping.GossipType != gossipmessages.GossipTypeCycleSYNC {
		return false
	}
	u := a.udp
	state := u.peers[id]
	if state == nil {
		state = &udpPeer{}
		u.peers[id] = state
	}
	if state.probe == 0 || !now.Before(state.deadline) {
		state.probe = u.sequence + 1
		state.deadline = now.Add(a.opts.ProbeTimeout)
	}
	if !u.send(info, a.udpPacket(udpPing, info, state.probe, ping.Digest, a.udpChanges(ping))) {
		return false
	}
	a.recordTraffic(peer.GetAddress(), "dispatch", "udp", "ping", ping.GossipType)
	a.count(metrics.GossipUDPAcceptedTotalCounter, 1)
	interval := min(time.Second, a.opts.ReachabilityTTL/3)
	if interval <= 0 || state.lastTCP.IsZero() || now.Sub(state.lastTCP) >= interval || state.lastAck.IsZero() ||
		now.Sub(state.lastAck) >= a.opts.ProbeTimeout || a.reachability.state(id) != vivid.ClusterReachabilityReachable {
		state.lastTCP = now
		a.count(metrics.GossipUDPReliableChecksTotalCounter, 1)
		return false
	}
	return true
}

func (a *Actor) drainUDP(ctx vivid.ActorContext, ready udpReady) {
	u := a.udp
	if u == nil || u != ready.transport {
		return
	}
	a.count(metrics.GossipUDPDroppedTotalCounter, u.dropped.Swap(0))
	for range 16 {
		select {
		case datagram := <-u.in:
			a.onUDP(ctx, datagram, time.Now())
		default:
			u.notified.Store(false)
			if len(u.in) != 0 && u.notified.CompareAndSwap(false, true) {
				u.notify()
			}
			return
		}
	}
	ctx.Tell(ctx.Ref(), udpReady{transport: u})
}

func (a *Actor) onUDP(ctx vivid.ActorContext, datagram udpDatagram, now time.Time) {
	packet := datagram.packet
	if a.stopping || a.info.Status != endpoint.StatusUp || packet.target != a.info.ID() || packet.targetSession != a.info.UDPSession {
		return
	}
	info := a.view.Members().Get(packet.source)
	if info == nil || info.UDPAddress == "" || info.UDPSession != packet.session || !observableMember(info.Status) {
		return
	}
	address, err := netip.ParseAddrPort(info.UDPAddress)
	if err != nil || netip.AddrPortFrom(address.Addr().Unmap(), address.Port()) != datagram.from {
		return
	}
	u := a.udp
	peer := u.peers[info.ID()]
	if peer == nil {
		peer = &udpPeer{}
		u.peers[info.ID()] = peer
	}
	if !peer.replay.accept(packet.sequence) {
		a.count(metrics.GossipUDPReplayedTotalCounter, 1)
		return
	}
	a.count(metrics.GossipUDPValidatedTotalCounter, 1)
	if packet.kind == udpPong {
		if packet.probe != peer.probe || !now.Before(peer.deadline) {
			return
		}
		peer.lastAck, peer.probe = now, 0
	} else if packet.kind != udpPing {
		return
	}
	message := "ping"
	if packet.kind == udpPong {
		message = "pong"
	}
	a.recordTraffic(info.ActorRef.GetAddress(), "receive", "udp", message, "")
	for _, change := range packet.changes {
		known := a.view.Members().Get(change.id)
		if known == nil || known.ID() == a.info.ID() {
			continue
		}
		known = known.Clone()
		known.Status = change.status
		version := versionvector.New()
		version.Update(change.id, change.revision)
		a.mergeMember(known, version)
	}
	if a.membersChanged {
		a.publishMembersChanged(ctx)
	}
	a.observeExchange(info, packet.digest)
	a.repairExchange(ctx, info, packet.digest, now)
	if packet.kind == udpPing {
		if u.send(info, a.udpPacket(udpPong, info, packet.probe, a.currentOutboundView().digest, nil)) {
			a.count(metrics.GossipUDPAcceptedTotalCounter, 1)
			a.recordTraffic(info.ActorRef.GetAddress(), "dispatch", "udp", "pong", "")
		}
	}
}
