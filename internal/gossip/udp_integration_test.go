package gossip_test

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

// udpFaultNetwork 只转发原始认证数据报，不解析或修改 Gossip 协议。
type udpFaultNetwork struct {
	mu                                  sync.Mutex
	front                               [2]*net.UDPConn
	backend                             [2]*net.UDPAddr
	blocked, reorder                    bool
	held                                [2][]byte
	last                                [2][]byte
	seen, dropped, forwarded, reordered uint64
	wg                                  sync.WaitGroup
}

func newUDPFaultNetwork(t *testing.T) *udpFaultNetwork {
	t.Helper()
	n := &udpFaultNetwork{}
	for i := range 2 {
		conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		n.front[i] = conn
		backend, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		n.backend[i] = backend.LocalAddr().(*net.UDPAddr)
		require.NoError(t, backend.Close())
	}
	for i := range 2 {
		n.wg.Add(1)
		go n.run(i)
	}
	t.Cleanup(func() {
		for _, conn := range n.front {
			_ = conn.Close()
		}
		n.wg.Wait()
	})
	return n
}

func (n *udpFaultNetwork) run(target int) {
	defer n.wg.Done()
	var buffer [2048]byte
	for {
		count, from, err := n.front[target].ReadFromUDP(buffer[:])
		if err != nil {
			return
		}
		source := 1 - target
		if from.String() != n.backend[source].String() {
			continue
		}
		data := bytes.Clone(buffer[:count])
		n.mu.Lock()
		n.seen++
		n.last[target] = data
		if n.blocked {
			n.dropped++
			n.mu.Unlock()
			continue
		}
		if n.reorder {
			if n.seen%3 == 0 {
				n.dropped++
				n.mu.Unlock()
				continue
			}
			if n.held[target] == nil {
				n.held[target] = data
				n.mu.Unlock()
				continue
			}
			held := n.held[target]
			n.held[target] = nil
			n.reordered++
			_, _ = n.front[source].WriteToUDP(data, n.backend[target])
			_, _ = n.front[source].WriteToUDP(data, n.backend[target]) // 重复
			_, _ = n.front[source].WriteToUDP(held, n.backend[target])
			n.forwarded += 3
			n.mu.Unlock()
			continue
		}
		_, _ = n.front[source].WriteToUDP(data, n.backend[target])
		n.forwarded++
		n.mu.Unlock()
	}
}

func (n *udpFaultNetwork) set(blocked, reorder bool) {
	n.mu.Lock()
	n.blocked, n.reorder = blocked, reorder
	n.held = [2][]byte{}
	n.mu.Unlock()
}
func (n *udpFaultNetwork) counts() (uint64, uint64, uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.seen, n.dropped, n.reordered
}

func TestGossipUDPMixedTransportFaultsAndRestart(t *testing.T) {
	udp := newUDPFaultNetwork(t)
	tcp := &gossipNetwork{groups: make(map[string]int), links: make(map[*gossipLink]struct{})}
	var front [2]net.Listener
	var backend, advertise [2]string
	for i := range 2 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		front[i] = listener
		advertise[i] = listener.Addr().String()
		tcp.groups[advertise[i]] = i
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		backend[i] = listener.Addr().String()
		require.NoError(t, listener.Close())
	}
	var systems [2]vivid.PrimaryActorSystem
	var refs [2]vivid.ActorRef
	var collectors [2]*metrics.DefaultMetrics
	t.Cleanup(func() {
		udp.set(false, false)
		tcp.partition(false)
		for _, sys := range systems {
			if sys != nil {
				_ = sys.Stop(3 * time.Second)
			}
		}
		tcp.mu.Lock()
		tcp.closed = true
		for link := range tcp.links {
			_ = link.front.Close()
			_ = link.back.Close()
		}
		tcp.mu.Unlock()
		for _, listener := range front {
			_ = listener.Close()
		}
		tcp.wg.Wait()
	})
	for i := range 2 {
		tcp.wg.Add(1)
		go tcp.proxy(front[i], backend[i], i)
	}
	start := func(i int) {
		collectors[i] = metrics.NewDefaultMetrics()
		sys := bootstrap.NewActorSystem(vivid.WithActorSystemRemoting(backend[i], advertise[i]), vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(collectors[i]),
			vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))),
			vivid.WithActorSystemRemotingOption(vivid.WithActorSystemRemotingReconnect(2, 20*time.Millisecond, 100*time.Millisecond, 2, false)))
		require.NoError(t, sys.Start())
		systems[i] = sys
		member := gossip.NewSnapshotActor(vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("udp-fault"), vivid.WithActorSystemClusterSeeds(advertise[1-i]),
			vivid.WithActorSystemClusterBootstrap(true), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(40*time.Millisecond),
			vivid.WithActorSystemClusterProbeTimeout(300*time.Millisecond), vivid.WithActorSystemClusterReachabilityTTL(1500*time.Millisecond),
			vivid.WithActorSystemClusterGracefulShutdownTimeout(300*time.Millisecond), vivid.WithActorSystemClusterGossipUDP(&vivid.ClusterGossipUDPOptions{Key: bytes.Repeat([]byte{7}, 32),
				BindAddress: udp.backend[i].String(), AdvertiseAddress: udp.front[i].LocalAddr().String()})))
		ref, err := sys.ActorOf(member)
		require.NoError(t, err)
		refs[i] = ref
		_, err = member.Readiness().Wait(sys, time.Second).Result()
		require.NoError(t, err)
	}
	read := func(i int) gossip.SnapshotResponse {
		result, err := systems[i].Ask(refs[i], gossip.TestSnapshotRequest{}, time.Second).Result()
		require.NoError(t, err)
		return result.(gossip.SnapshotResponse)
	}
	start(0)
	start(1)
	healthy := func() bool {
		a, b := read(0), read(1)
		if a.Snapshot.Len() != 2 || b.Snapshot.Len() != 2 || a.View.Fingerprint() != b.View.Fingerprint() {
			return false
		}
		for _, s := range []gossip.SnapshotResponse{a, b} {
			for _, m := range s.Snapshot.Members() {
				if m.ID != s.ID && m.Reachability != vivid.ClusterReachabilityReachable {
					return false
				}
			}
		}
		return true
	}
	require.Eventually(t, healthy, 5*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		return collectors[0].Snapshot().CounterOrZero(metrics.GossipUDPValidatedTotalCounter) > 2 && collectors[1].Snapshot().CounterOrZero(metrics.GossipUDPValidatedTotalCounter) > 2
	}, 3*time.Second, 20*time.Millisecond)
	// 仅 UDP 中断：保持原 TCP 观察与成员收敛，且确实丢弃了数据报。
	_, beforeDrop, _ := udp.counts()
	beforeTCP := collectors[0].Snapshot().CounterOrZero(metrics.RemotingEnvelopSentTotalCounter)
	udp.set(true, false)
	require.Eventually(t, func() bool { _, d, _ := udp.counts(); return d >= beforeDrop+12 }, 2*time.Second, 20*time.Millisecond)
	require.True(t, healthy())
	require.Eventually(t, func() bool {
		return collectors[0].Snapshot().CounterOrZero(metrics.RemotingEnvelopSentTotalCounter) > beforeTCP
	}, 2*time.Second, 20*time.Millisecond)
	// UDP 恢复后混入丢包、重复和乱序，不能污染成员记录或放大登记。
	udp.set(false, true)
	require.Eventually(t, func() bool { _, _, r := udp.counts(); return r >= 8 }, 3*time.Second, 20*time.Millisecond)
	require.True(t, healthy())
	udp.set(false, false)
	// 仅 TCP 中断：UDP 仍真实往返，但不能续期公开的 TCP 可达性。
	tcp.partition(true)
	beforeUDP := collectors[0].Snapshot().CounterOrZero(metrics.GossipUDPValidatedTotalCounter)
	require.Eventually(t, func() bool {
		s := read(0)
		for _, m := range s.Snapshot.Members() {
			if m.ID != s.ID {
				return m.Reachability == vivid.ClusterReachabilityUnreachable
			}
		}
		return false
	}, 4*time.Second, 20*time.Millisecond)
	require.Greater(t, collectors[0].Snapshot().CounterOrZero(metrics.GossipUDPValidatedTotalCounter), beforeUDP)
	tcp.partition(false)
	require.Eventually(t, healthy, 5*time.Second, 20*time.Millisecond)
	// 相同地址重启生成新实例和 UDP 会话；重放旧启动数据报不能恢复旧成员。
	oldID := read(1).ID
	udp.mu.Lock()
	oldPacket := bytes.Clone(udp.last[0])
	udp.mu.Unlock()
	require.NoError(t, systems[1].Stop(3*time.Second))
	systems[1] = nil
	start(1)
	require.NotEqual(t, oldID, read(1).ID)
	require.Eventually(t, healthy, 5*time.Second, 20*time.Millisecond)
	_, err := udp.front[1].WriteToUDP(oldPacket, udp.backend[0])
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, exists := read(0).Snapshot.Member(oldID); return !exists }, 3*time.Second, 20*time.Millisecond)
	require.True(t, healthy())
	for _, collector := range collectors {
		s := collector.Snapshot()
		require.Greater(t, s.CounterOrZero(metrics.GossipUDPSentBytesTotalCounter), uint64(0))
		require.Greater(t, s.CounterOrZero(metrics.GossipUDPReceivedBytesTotalCounter), uint64(0))
	}
}
