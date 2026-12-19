package routing

import (
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func TestListingBoundsAndBudget(t *testing.T) {
	for _, count := range []uint32{MaxEndpoints + 1, ^uint32(0)} {
		w := serialization.NewWriter()
		w.Write("cluster", "node", "service", OK, count)
		r := serialization.NewReader(w.Bytes())
		var listing Listing
		require.ErrorIs(t, listing.Decode(r, &listing), vivid.ErrorServiceOverloaded)
		require.Nil(t, listing.Entries)
	}
	message := &Listing{Cluster: "cluster", Instance: "node", Service: "service", Entries: []Endpoint{{ID: "registration", Ref: "127.0.0.1:1234/worker"}}}
	w := serialization.NewWriter()
	require.NoError(t, message.Encode(w, message))
	var decoded Listing
	require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
	require.Equal(t, message, &decoded)
	var limited Listing
	require.ErrorIs(t, limited.Decode(serialization.NewReader(w.Bytes(), serialization.DecodeLimits{MaxAllocationBytes: 1}), &limited), serialization.ErrDecodeLimit)
	oversized := &Listing{Entries: make([]Endpoint, MaxEndpoints+1)}
	require.ErrorIs(t, oversized.Encode(serialization.NewWriter(), oversized), vivid.ErrorServiceOverloaded)
}

func TestSetRouteesRejectsCountBeforeAllocation(t *testing.T) {
	w := serialization.NewWriter()
	w.Write(uint32(MaxEndpoints + 1))
	var message vivid.RouterSetRoutees
	require.ErrorIs(t, (&Codec{}).Decode(serialization.NewReader(w.Bytes()), &message), vivid.ErrorServiceOverloaded)
	require.Nil(t, message.Routees)
}
