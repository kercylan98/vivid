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

func TestSharding_BootstrapDataCenterBinding(t *testing.T) {
	credential := &CoordinationBootstrap{NodeID: 4, Address: "four:9104", DataCenter: "new-region", Revision: 2, Digest: [32]byte{1}}
	o := NewActorSystemClusterOptions(WithActorSystemClusterName("regional"), WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "one:9101"}), WithActorSystemClusterDataCenter("new-region"), WithActorSystemClusterSharding(ClusterShardingOptions{
		Shards: []ClusterShardOptions{{Voters: []uint64{1}}}, NodeID: 4, Path: "node-4", Create: true, Bootstraps: map[uint32]*CoordinationBootstrap{0: credential},
	}))
	require.NoError(t, o.Validate(), "新节点及地域不需要加入原始目录")
	for _, dc := range []string{"", "other"} {
		o.DataCenter = dc
		require.Error(t, o.Validate(), "本机声明必须匹配引导凭据的地域")
	}
}
