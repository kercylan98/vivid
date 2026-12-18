package remoting

import (
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestPressureOutbound_EncodingAndOldestRelease(t *testing.T) {
	o, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	a := NewOutboundAdmission(vivid.ActorSystemRemotingOptions{Observation: o, MaxPendingEnvelops: 4, MaxTotalPendingEnvelops: 4}, nil, nil)
	x, err := a.reserve(newAdmissionTestEnvelop("peer:1"))
	require.NoError(t, err)
	y, err := a.reserve(newAdmissionTestEnvelop("peer:1"))
	require.NoError(t, err)
	p := o.SnapshotSystem().Pressures[0]
	require.EqualValues(t, 2, p.PendingItems)
	require.False(t, p.BytesKnown)
	require.Equal(t, x.admittedAt, p.OldestAt)
	observeOutboundEncoded(y, 25)
	p = o.SnapshotSystem().Pressures[0]
	require.EqualValues(t, 1, p.EncodedItems)
	require.EqualValues(t, 25, p.EncodedBytes)
	require.False(t, p.BytesKnown)
	finishOutboundEnvelop(x, true)
	p = o.SnapshotSystem().Pressures[0]
	require.True(t, p.BytesKnown)
	require.EqualValues(t, 25, p.PendingBytes)
	require.Equal(t, y.admittedAt, p.OldestAt)
	finishOutboundEnvelop(x, true)
	finishOutboundEnvelop(y, false)
	p = o.SnapshotSystem().Pressures[0]
	require.Zero(t, p.PendingItems)
	require.Zero(t, p.EncodedBytes)
	require.True(t, p.OldestAt.IsZero())
}
