package vivid

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSharding_ConfigurationAndClone(t *testing.T) {
	shards := ClusterShardingOptions{Shards: []ClusterShardOptions{{Voters: []uint64{1, 2, 3}, PrimaryDataCenter: "east", MinDataCenters: 2}}, DataCenters: map[uint64]string{1: "east", 2: "east", 3: "west"}}
	options := NewActorSystemClusterOptions(WithActorSystemClusterName("sharded"), WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "node1:9001", 2: "node2:9001", 3: "node3:9001"}), WithActorSystemClusterSharding(shards))
	require.NoError(t, options.Validate())
	shards.Shards[0].Voters[0] = 9
	shards.DataCenters[2] = "west"
	require.Equal(t, uint64(1), options.Sharding.Shards[0].Voters[0])
	require.Equal(t, "east", options.Sharding.DataCenters[2])
	require.NoError(t, options.Sharding.Shards[0].ValidatePlacement(options.Sharding.DataCenters, []uint64{1, 2, 3}))
	require.Error(t, options.Sharding.Shards[0].ValidatePlacement(options.Sharding.DataCenters, []uint64{1, 3}))
	options.Sharding.Shards[0].Learners = []uint64{1}
	require.Error(t, options.Validate())
}
