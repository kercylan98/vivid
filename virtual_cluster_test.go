package vivid_test

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestVirtualRoutingOptions_ValidateAndClusterSnapshot(t *testing.T) {
	o := vivid.VirtualActorRoutingOptions{FirstCandidates: map[string]string{"worker": "127.0.0.1:9001"}}
	require.NoError(t, o.Validate())
	require.Zero(t, o.Timeout)
	o.PreferredDataCenters = map[string]string{"counter": "east"}
	for _, change := range []func(*vivid.VirtualActorRoutingOptions){
		func(o *vivid.VirtualActorRoutingOptions) { o.CacheCapacity = -1 },
		func(o *vivid.VirtualActorRoutingOptions) {
			o.PreferredDataCenters = map[string]string{"worker": "east"}
		},
		func(o *vivid.VirtualActorRoutingOptions) {
			o.PreferredDataCenters = map[string]string{"counter": "bad dc"}
		},
		func(o *vivid.VirtualActorRoutingOptions) { o.RoutingConcurrency = -1 },
		func(o *vivid.VirtualActorRoutingOptions) { o.Timeout = -1 },
		func(o *vivid.VirtualActorRoutingOptions) { o.HeartbeatInterval = -1 },
		func(o *vivid.VirtualActorRoutingOptions) { o.FailureTimeout = -1 },
		func(o *vivid.VirtualActorRoutingOptions) { o.FailureTimeout = 2 * time.Second },
		func(o *vivid.VirtualActorRoutingOptions) { o.FirstCandidates = map[string]string{"": "127.0.0.1:9001"} },
		func(o *vivid.VirtualActorRoutingOptions) {
			o.FirstCandidates = map[string]string{"worker": "0.0.0.0:9001"}
		},
	} {
		copy := o
		change(&copy)
		require.ErrorIs(t, copy.Validate(), vivid.ErrorIllegalArgument)
	}
	members := map[uint64]string{1: "127.0.0.1:9000"}
	option := vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("owners"),
		vivid.WithActorSystemClusterCoordinationMembers(members), vivid.WithActorSystemClusterVirtualActorRouting(o))
	members[1], o.FirstCandidates["worker"] = "changed:9000", "changed:9001"
	first := vivid.NewActorSystemOptions(option)
	o.PreferredDataCenters["counter"] = "west"
	first.ClusterOptions.VirtualActorRouting.PreferredDataCenters["counter"] = "north"
	require.Equal(t, 30*time.Second, first.ClusterOptions.VirtualActorRouting.RebalanceInterval)
	require.NoError(t, first.ClusterOptions.Validate())
	require.Equal(t, "127.0.0.1:9000", first.ClusterOptions.CoordinationMembers[1])
	require.Equal(t, 5*time.Second, first.ClusterOptions.VirtualActorRouting.Timeout)
	require.Equal(t, time.Second, first.ClusterOptions.VirtualActorRouting.HeartbeatInterval)
	require.Equal(t, 10*time.Second, first.ClusterOptions.VirtualActorRouting.FailureTimeout)
	first.ClusterOptions.VirtualActorRouting.FirstCandidates["worker"] = "other:9001"
	second := vivid.NewActorSystemOptions(option)
	require.Equal(t, "east", second.ClusterOptions.VirtualActorRouting.PreferredDataCenters["counter"])
	require.Equal(t, "127.0.0.1:9001", second.ClusterOptions.VirtualActorRouting.FirstCandidates["worker"])
	third := vivid.NewActorSystemOptions(vivid.WithActorSystemOptions(second))
	second.ClusterOptions.CoordinationMembers[1] = "later:9000"
	require.Equal(t, "127.0.0.1:9000", third.ClusterOptions.CoordinationMembers[1])
	for _, badMembers := range []map[uint64]string{{0: "127.0.0.1:9000"}, {1: "0.0.0.0:9000"}, {1: "127.0.0.1:9000", 2: " 127.0.0.1:9000 "}} {
		options := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("owners"),
			vivid.WithActorSystemClusterCoordinationMembers(badMembers), vivid.WithActorSystemClusterVirtualActorRouting(vivid.VirtualActorRoutingOptions{}))
		require.ErrorIs(t, options.Validate(), vivid.ErrorIllegalArgument)
	}
}
