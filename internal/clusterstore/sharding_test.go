package clusterstore

import (
	"path/filepath"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestSharding_ManifestWALAndSnapshotIdentity(t *testing.T) {
	o := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("sharded"), vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "node1:9001", 2: "node2:9001"}), vivid.WithActorSystemClusterSharding(vivid.ClusterShardingOptions{Shards: []vivid.ClusterShardOptions{{Voters: []uint64{1}}, {Voters: []uint64{2}}}, DataCenters: map[uint64]string{1: "east", 2: "west"}}))
	first, second := ShardConfig(o, 0, 1), ShardConfig(o, 1, 2)
	require.NotEqual(t, first.GroupID, second.GroupID)
	require.Equal(t, first.Manifest, second.Manifest)
	path := filepath.Join(t.TempDir(), "node.wal")
	s, err := CreateRaftStorage(path, first)
	require.NoError(t, err)
	n, err := NewRaftNode(s)
	require.NoError(t, err)
	_, err = n.Campaign()
	require.NoError(t, err)
	store, err := replayRaftStore(n, new(Store), nil)
	require.NoError(t, err)
	require.Equal(t, SnapshotIdentity(first), store.manifest)
	// 即便成员与目录相同，固定配置快照也不能安装到兄弟分片。
	sibling := first
	sibling.GroupID = second.GroupID
	target, err := CreateRaftStorage(filepath.Join(t.TempDir(), "sibling.wal"), sibling)
	require.NoError(t, err)
	require.ErrorIs(t, target.InstallSnapshot(RaftSnapshot{Index: store.Index(), Term: 1, Data: store.Snapshot()}), ErrRaftIdentity)
	require.NoError(t, target.Close())
	require.NoError(t, s.Compact(store.Snapshot()))
	require.NoError(t, s.Close())
	o.Sharding.DataCenters[1] = "other"
	_, err = OpenRaftStorage(path, ShardConfig(o, 0, 1))
	require.ErrorIs(t, err, ErrRaftIdentity)
	s, err = OpenRaftStorage(path, first)
	require.NoError(t, err)
	defer s.Close()
	n, err = NewRaftNode(s)
	require.NoError(t, err)
	restored, err := replayRaftStore(n, new(Store), nil)
	require.NoError(t, err)
	require.Equal(t, SnapshotIdentity(first), restored.manifest)
	store.manifest = [32]byte{}
	require.ErrorIs(t, checkStoreRegistration(first, store), ErrRaftIdentity)
}
