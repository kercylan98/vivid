package gossip_test

import (
	"net"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/ves"
	"github.com/stretchr/testify/require"
)

type trafficSink struct {
	events chan ves.ClusterGossipTrafficEvent
}

func (s *trafficSink) OnReceive(ctx vivid.ActorContext) {
	switch message := ctx.Message().(type) {
	case *vivid.OnLaunch:
		ctx.EventStream().Subscribe(ctx, ves.ClusterGossipTrafficEvent{})
	case ves.ClusterGossipTrafficEvent:
		select {
		case s.events <- message:
		default:
		}
	}
}

func TestGossipTrafficRealTCP(t *testing.T) {
	var seed string
	events := make(chan ves.ClusterGossipTrafficEvent, 32)
	for range 2 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		system := bootstrap.NewActorSystem(vivid.WithActorSystemRemoting(address), vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError), log.WithErrorStack(false))))
		require.NoError(t, system.Start())
		t.Cleanup(func() { require.NoError(t, system.Stop(3*time.Second)) })
		_, err = system.ActorOf(&trafficSink{events: events})
		require.NoError(t, err)
		options := []vivid.ActorSystemClusterOption{vivid.WithActorSystemClusterName("traffic-real-tcp"), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(50 * time.Millisecond), vivid.WithActorSystemClusterGracefulShutdownTimeout(100 * time.Millisecond), vivid.WithActorSystemClusterGossipTrafficObservation(true)}
		if seed != "" {
			options = append(options, vivid.WithActorSystemClusterSeeds(seed))
		}
		actor := gossip.New(vivid.NewActorSystemClusterOptions(options...))
		_, err = system.ActorOf(actor)
		require.NoError(t, err)
		_, err = actor.Readiness().Wait(system, 2*time.Second).Result()
		require.NoError(t, err)
		seed = address
	}
	seen := map[string]map[string]bool{}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event := <-events:
			require.NotEmpty(t, event.LocalID)
			require.LessOrEqual(t, len(event.Records), 128)
			if seen[event.LocalAddress] == nil {
				seen[event.LocalAddress] = map[string]bool{}
			}
			for _, record := range event.Records {
				if record.Transport == "remoting" && record.Count > 0 {
					seen[event.LocalAddress][record.Direction] = true
				}
			}
			complete := len(seen) == 2
			for _, directions := range seen {
				complete = complete && directions["dispatch"] && directions["receive"]
			}
			if complete {
				return
			}
		case <-deadline:
			t.Fatalf("missing real TCP send/receive observations: %+v", seen)
		}
	}
}
