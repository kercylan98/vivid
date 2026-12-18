package clusterstore

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestMemberRegion_CommittedIdentityAndBootstrapPersistence(t *testing.T) {
	initial := RaftConfig{GroupID: "regional-members", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "one:9101", DataCenter: "east"}}}
	path := filepath.Join(t.TempDir(), "source.wal")
	storage, err := CreateRaftStorage(path, initial)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	members := append([]RegisteredMember(nil), initial.Registration...)
	members = append(members, RegisteredMember{ID: 4, Address: "four:9104", DataCenter: "new-region"})
	proposeCommand(t, node, memberRegistration(t, 0, members...))
	store, err := replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	command, err := store.PrepareLearnerReservation(initial, 4)
	require.NoError(t, err)
	proposeCommand(t, node, command)
	store, err = replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	bootstrap, _, err := store.reservedRaftBootstrap(initial, 4)
	require.NoError(t, err)
	require.Equal(t, "new-region", bootstrap.Bootstrap.DataCenter)
	require.True(t, validRaftConfigRecord(encodeRaftConfig(bootstrap)))
	observer := &RaftActor{opts: RaftActorOptions{Config: initial}, node: node, storage: storage, store: store, lifetime: &raftActorLifetime{}, applied: store.Index()}
	plain := observer.observation()
	require.Nil(t, plain.Preparation, "普通采样不得暴露引导凭据")
	sampled := observer.observation(4)
	require.Empty(t, sampled.PreparationError)
	require.NotNil(t, sampled.Preparation)
	require.Equal(t, sampled.Status.Applied, sampled.Preparation.Applied)
	require.Equal(t, "new-region", sampled.Preparation.DataCenter)
	require.Equal(t, "new-region", sampled.Preparation.Bootstrap.DataCenter)
	sampled.Preparation.Bootstrap.DataCenter = "mutated"
	require.Equal(t, "new-region", observer.observation(4).Preparation.Bootstrap.DataCenter)
	invalid := observer.observation(1)
	require.NotEmpty(t, invalid.PreparationError)
	require.Empty(t, invalid.Error, "目标准备查询失败不能污染整片状态")
	wrong := bootstrap
	copy := *bootstrap.Bootstrap
	copy.DataCenter = "other"
	wrong.Bootstrap = &copy
	require.ErrorIs(t, checkStoreRegistration(wrong, store), ErrRaftIdentity)

	// 追加登记须保留旧地域，清空或变更都不能重新解释已有投票者身份。
	for _, dc := range []string{"", "west"} {
		comparison, err := Restore(store.Snapshot())
		require.NoError(t, err)
		changed := append([]RegisteredMember(nil), members...)
		changed[0].DataCenter = dc
		_, revision, err := store.RegisteredMembers()
		require.NoError(t, err)
		result := apply(t, comparison, memberRegistration(t, revision, changed...))
		require.ErrorIs(t, result.Err, ErrMemberRegistrationConflict)
	}
	// 持久化配置与快照都包含地域，原配置可以恢复，地域篡改不能重开。
	targetPath := filepath.Join(t.TempDir(), "target.wal")
	target, err := CreateRaftStorage(targetPath, bootstrap)
	require.NoError(t, err)
	require.NoError(t, target.Close())
	_, err = OpenRaftStorage(targetPath, wrong)
	require.ErrorIs(t, err, ErrRaftIdentity)
	target, err = OpenRaftStorage(targetPath, bootstrap)
	require.NoError(t, err)
	require.NoError(t, target.Close())
	require.NoError(t, storage.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, initial)
	require.NoError(t, err)
	defer storage.Close()
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	restored, err := replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	got, _, err := restored.RegisteredMembers()
	require.NoError(t, err)
	require.Equal(t, members, got)
}

func TestMemberRegion_ValidationPlacementAndManifest(t *testing.T) {
	for _, dc := range []string{"bad region", "bad\nregion", string(bytes.Repeat([]byte{'x'}, 129))} {
		_, err := RegisterMembersCommand(0, []RegisteredMember{{ID: 1, Address: "one:9101", DataCenter: dc}})
		require.ErrorIs(t, err, ErrInvalidCommand)
		require.Error(t, (CoordinationLearnerRequest{ID: 4, Address: "four:9104", DataCenter: dc}).Validate())
	}
	store := new(Store)
	require.True(t, apply(t, store, memberRegistration(t, 0, RegisteredMember{ID: 1, Address: "one:9101", DataCenter: "east"}, RegisteredMember{ID: 4, Address: "four:9104", DataCenter: "west"})).Applied)
	a := &RaftActor{store: store, opts: RaftActorOptions{Placement: &ShardPlacement{Policy: vivid.ClusterShardOptions{PrimaryDataCenter: "east"}, DataCenters: map[uint64]string{4: "east"}}}}
	require.False(t, a.validPlacement([]uint64{4}), "本地预声明不能覆盖已提交地域")
	require.True(t, a.validPlacement([]uint64{1}))

	o := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("dynamic"), vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "one:9101"}), vivid.WithActorSystemClusterSharding(vivid.ClusterShardingOptions{Shards: []vivid.ClusterShardOptions{{Voters: []uint64{1}}}, DataCenters: map[uint64]string{1: "east"}}))
	manifest := ShardingManifest(o)
	o.CoordinationMembers[4], o.Sharding.DataCenters[4] = "four:9104", "new-region"
	require.Equal(t, manifest, ShardingManifest(o), "非初始成员声明不改变固定逻辑组身份")
	o.Sharding.DataCenters[1] = "west"
	require.NotEqual(t, manifest, ShardingManifest(o), "原始成员地域仍是不可变组锚点")
}
