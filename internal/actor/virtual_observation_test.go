package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

type observationStateWorker struct {
	save  vivid.VirtualStateSaver
	trace chan observability.TraceContext
	saved chan error
}

func (a *observationStateWorker) OnRestoreVirtualState(_ []byte, save vivid.VirtualStateSaver) error {
	a.save = save
	return nil
}
func (a *observationStateWorker) OnReceive(ctx vivid.ActorContext) {
	if _, ok := ctx.Message().(*Ref); ok {
		a.trace <- ctx.Observation()
		a.saved <- a.save([]byte("state-body-not-observed"))
		ctx.Reply(ctx.Message())
	}
}

func TestVirtualObservation_TCPColdAndCachedRoute(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	ownerObserver, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	callerObserver, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	install := func(s *System, o *observability.Observer) {
		s.observer = o
		s.options.Observation = o
		s.options.RemotingOptions.Observation = o
		s.remotingEnvelopHandler = remoting.NewActorSystemEnvelopHandler(s, s, *s.options.RemotingOptions)
	}
	traces := make(chan observability.TraceContext, 2)
	saves := make(chan error, 2)
	_, ownerClient := newRoutedOwner(t, n, 4, make(chan routedObservation, 2), func(s *System, _ *virtualOwnershipClient) {
		install(s, ownerObserver)
		s.options.VirtualActors["worker"] = virtualRegistrationForTest("worker", virtualActorTestFactory(func(string, string) vivid.Actor { return &observationStateWorker{trace: traces, saved: saves} }))
	})
	caller := newRemoteControlSystemAt(t, n, 5, nil, func(s *System) { install(s, callerObserver) })
	client := remoteOwnershipClient(t, caller, n)
	router, err := newVirtualRouter(client, 8, 4, map[string]string{"worker": ownerClient.currentOwner().Address})
	require.NoError(t, err)
	for call := 0; call < 2; call++ {
		trace := callerObserver.NewContext(observability.TraceContext{})
		ctx, cancel := context.WithTimeout(virtualObservationContext(context.Background(), virtualObservation{trace, "business-request", "business-message"}), 5*time.Second)
		status, err := router.route(ctx, virtualKey{"worker", "observed"}, caller.Ref(), caller.Ref())
		cancel()
		require.NoError(t, err)
		require.Equal(t, virtual.DeliveryAccepted, status)
		require.Equal(t, trace, receiveRetryResult(t, traces))
		require.NoError(t, receiveRetryResult(t, saves))
		layers := map[string]bool{}
		for _, e := range callerObserver.ReadEvents(observability.Query{TraceID: trace.TraceID, Limit: 256}).Events {
			if e.Kind == observability.KindVirtual {
				layers[e.Layer] = true
				require.GreaterOrEqual(t, e.Duration, time.Duration(0))
			}
		}
		require.True(t, layers["virtual.route"])
		require.True(t, layers["virtual.delivery"])
		if call == 0 {
			require.True(t, layers["virtual.lookup"])
			require.True(t, layers["virtual.discovery"])
			require.True(t, layers["virtual.activation"])
			ownerLayers := map[string]bool{}
			for _, e := range ownerObserver.ReadEvents(observability.Query{TraceID: trace.TraceID, Limit: 256}).Events {
				ownerLayers[e.Layer] = true
			}
			require.True(t, ownerLayers["virtual.state.restore"], "恢复继承触发激活的业务链路")
		} else {
			require.False(t, layers["virtual.lookup"])
			require.False(t, layers["virtual.discovery"])
			require.False(t, layers["virtual.activation"], "缓存命中不伪造未发生的阶段")
		}
	}
	var savesSeen int
	var cursor uint64
	for {
		page := ownerObserver.ReadEvents(observability.Query{Cursor: cursor, Limit: 256})
		for _, e := range page.Events {
			if e.Layer == "virtual.state.save" {
				savesSeen++
				require.True(t, e.Context.IsValid())
			}
		}
		if !page.Truncated || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	require.Equal(t, 2, savesSeen)
}
