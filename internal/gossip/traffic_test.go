package gossip

import (
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/stretchr/testify/require"
)

func TestTrafficBoundedWindowsAndDisabled(t *testing.T) {
	a, _ := newViewStableActor(endpoint.StatusUp)
	a.recordTraffic("peer", "dispatch", "remoting", "ping", "")
	require.Nil(t, a.traffic)
	a.opts.ObserveGossipTraffic = true
	for i := 0; i < trafficRecordsLimit+8; i++ {
		a.recordTraffic(fmt.Sprint(i), "dispatch", "remoting", "ping", "")
	}
	a.recordTraffic("0", "dispatch", "remoting", "ping", "")
	require.Len(t, a.traffic.records, trafficRecordsLimit)
	require.Nil(t, a.takeTraffic(time.Now()))
	event := a.takeTraffic(time.Now().Add(time.Second))
	require.NotNil(t, event)
	require.Equal(t, uint64(8), event.Dropped)
	require.Len(t, event.Records, trafficRecordsLimit)
	for _, record := range event.Records {
		if record.PeerAddress == "0" {
			require.Equal(t, uint64(2), record.Count)
		}
	}
	require.Nil(t, a.takeTraffic(time.Now().Add(2*time.Second)))
	a.recordTraffic("next", "receive", "udp", "pong", "")
	next := a.takeTraffic(time.Now().Add(3 * time.Second))
	require.Len(t, next.Records, 1)
	require.Len(t, event.Records, trafficRecordsLimit, "发布的批次不能被后续聚合修改")
}

func TestTrafficProtocolExchangeAndTimeout(t *testing.T) {
	a, b, aCtx, bCtx := newPongAckActors()
	a.opts.ObserveGossipTraffic, b.opts.ObserveGossipTraffic = true, true
	a.onSpreadGossip(aCtx, gossipmessages.NewSpreadGossip(gossipmessages.GossipTypeCycleSYNC))
	require.NotNil(t, a.traffic)
	b.onPing(bCtx, a.prepareExchange(b.info.ActorRef, gossipmessages.GossipTypeCycleSYNC))
	require.NotNil(t, b.traffic)
	var received, replied bool
	for key := range b.traffic.records {
		received = received || key.direction == "receive" && key.message == "ping"
		replied = replied || key.direction == "dispatch" && key.message == "ack"
	}
	require.True(t, received)
	require.True(t, replied)
	now := time.Now()
	for peer, probe := range a.reachability.pending {
		probe.deadline = now.Add(-time.Millisecond)
		a.reachability.pending[peer] = probe
	}
	a.refreshReachability(aCtx, now)
	timeouts := 0
	for key, record := range a.traffic.records {
		if key.direction == "timeout" {
			timeouts += int(record.Count)
		}
	}
	require.Equal(t, 1, timeouts)
	a.refreshReachability(aCtx, now)
	count := 0
	for key, record := range a.traffic.records {
		if key.direction == "timeout" {
			count += int(record.Count)
		}
	}
	require.Equal(t, timeouts, count, "过期探测只记一次，不创建额外探测")
}
