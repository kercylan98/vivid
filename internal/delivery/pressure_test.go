package delivery

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestPressureProducer_AttemptsKeepLogicalIdentity(t *testing.T) {
	o, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	p, err := NewProducer(context.Background(), "local", "orders", vivid.DeliveryProducerOptions{Capacity: 2, MaxBytes: 100, RetryInterval: time.Millisecond}, offlineRPC, bytesEncoder, o)
	require.NoError(t, err)
	r, err := p.Enqueue(context.Background(), []byte("private-payload"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var n int
		for _, e := range o.ReadEvents(observability.Query{}).Events {
			if e.MessageID != "" && e.AttemptID != "" {
				n++
			}
		}
		return n >= 4
	}, time.Second, time.Millisecond)
	p.mu.Lock()
	want := p.id + "/1"
	p.mu.Unlock()
	ids := map[string]bool{}
	for _, e := range o.ReadEvents(observability.Query{}).Events {
		if e.AttemptID != "" && e.MessageID != "" {
			require.Equal(t, want, e.MessageID)
			ids[e.AttemptID] = true
		}
	}
	require.GreaterOrEqual(t, len(ids), 2)
	var pressure observability.PressureSnapshot
	for _, s := range o.SnapshotSystem().Pressures {
		if s.Component == observability.PressureDeliveryProducer {
			pressure = s
		}
	}
	require.EqualValues(t, 1, pressure.PendingItems)
	require.EqualValues(t, len("private-payload"), pressure.PendingBytes)
	require.False(t, pressure.OldestAt.IsZero())
	require.Equal(t, observability.AgeAdmitted, pressure.AgeOrigin)
	require.NoError(t, p.Close())
	require.NotNil(t, r)
	require.Empty(t, o.SnapshotSystem().Pressures)
}
