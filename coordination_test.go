package vivid_test

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestCoordinationOptions_ValidateAndSnapshot(t *testing.T) {
	valid := vivid.ClusterCoordinationOptions{NodeID: 1, Path: "node.wal"}
	require.NoError(t, valid.Validate())
	require.Zero(t, valid.HeartbeatInterval)
	for _, change := range []func(*vivid.ClusterCoordinationOptions){
		func(o *vivid.ClusterCoordinationOptions) { o.NodeID = 0 },
		func(o *vivid.ClusterCoordinationOptions) { o.Path = "" },
		func(o *vivid.ClusterCoordinationOptions) { o.HeartbeatInterval = -1 },
		func(o *vivid.ClusterCoordinationOptions) { o.ElectionMin = time.Millisecond },
		func(o *vivid.ClusterCoordinationOptions) { o.ElectionMax = time.Second },
	} {
		o := valid
		change(&o)
		require.ErrorIs(t, o.Validate(), vivid.ErrorIllegalArgument)
	}
	option := vivid.WithActorSystemClusterCoordination(valid)
	valid.Path = "later.wal"
	first := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("owners"),
		vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "127.0.0.1:9000"}), option)
	require.NoError(t, first.Validate())
	require.Equal(t, "node.wal", first.Coordination.Path)
	require.Equal(t, 100*time.Millisecond, first.Coordination.HeartbeatInterval)
	first.Coordination.NodeID = 2
	require.ErrorIs(t, first.Validate(), vivid.ErrorIllegalArgument)
}
