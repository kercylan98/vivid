package actor

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestClusterStore_CapacityPolicyTCPAndRestart(t *testing.T) {
	address := admissionSystemAddress(t)
	options := coordinationTestOptions(filepath.Join(t.TempDir(), "policy.wal"), address)
	limits := vivid.ClusterStorageOptions{Bytes: 256, Entries: 1, ValueBytes: 4, ActorStateBytes: 128 << 10}
	policy := vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterStorage(limits))
	owner := publicVirtualSystem(t, address, testCoordinationOption(options), policy)
	waitCoordinationLeader(t, owner)
	caller := publicVirtualSystem(t, admissionSystemAddress(t), storeTestOptions(options.GroupID, options.Members), policy)
	store := caller.Cluster().Store("policy")
	revision, err := store.Create(context.Background(), "one", []byte("data"))
	require.NoError(t, err)
	_, err = store.Create(context.Background(), "two", nil)
	require.ErrorIs(t, err, vivid.ErrorClusterStoreCapacity)
	_, err = store.CompareAndSwap(context.Background(), "one", revision, []byte("large"))
	require.ErrorIs(t, err, vivid.ErrorClusterStoreCapacity)
	// 不同策略的业务入口须在通信身份边界拒绝，不能读取另一个策略的状态。
	mismatch := publicVirtualSystem(t, admissionSystemAddress(t), storeTestOptions(options.GroupID, options.Members))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err = mismatch.Cluster().Store("policy").Get(ctx, "one")
	require.Error(t, err)
	require.NoError(t, owner.Stop(3*time.Second))
	options.Create = false
	owner = publicVirtualSystem(t, address, testCoordinationOption(options), policy)
	waitCoordinationLeader(t, owner)
	record, err := store.Get(context.Background(), "one")
	require.NoError(t, err)
	require.Equal(t, revision, record.Revision)
	require.Equal(t, "data", string(record.Value))
	require.NoError(t, store.Delete(context.Background(), "one", revision))
	_, err = store.Create(context.Background(), "two", []byte("next"))
	require.NoError(t, err, "删除释放自定义记录额度")
}

func TestClusterStore_CapacityPolicyLearnerSnapshotAndRestart(t *testing.T) {
	address, targetAddress := admissionSystemAddress(t), admissionSystemAddress(t)
	options := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), address)
	policy := vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterStorage(vivid.ClusterStorageOptions{Bytes: 32 << 20, ActorStateBytes: 128 << 10}))
	source := coordinationTestSystem(t, options, policy)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	revision, err := source.Cluster().Store("policy").Create(context.Background(), "durable", []byte("before learner"))
	require.NoError(t, err)
	prepared, err := source.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 4, Address: targetAddress}).Result()
	require.NoError(t, err)
	compacted, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeCompact{}, 3*time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, compacted.(clusterstore.RaftRuntimeResult).Err)
	request := clusterstore.CoordinationLearnerAdmission{ID: 4, ReservationRevision: prepared.ReservationRevision, ExpectedVersion: 1, Timeout: 5 * time.Second}
	pending := source.admitCoordinationLearner(request)
	targetOptions := options
	targetOptions.NodeID, targetOptions.Path, targetOptions.Bootstrap = 4, filepath.Join(t.TempDir(), "target.wal"), prepared.Bootstrap
	bootstrap := vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterBootstrap(true))
	target := coordinationTestSystem(t, targetOptions, policy, bootstrap)
	require.NoError(t, target.Start())
	_, err = pending.Result()
	require.NoError(t, err, "新策略随实际 TCP 快照追平与接纳保留")
	require.Eventually(t, func() bool {
		status, err := target.coordinationStatus(time.Second).Result()
		return err == nil && status.Learner && !status.Bootstrapping && status.ConfigurationVersion == 2
	}, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, target.Stop(3*time.Second))
	targetOptions.Create = false
	target = coordinationTestSystem(t, targetOptions, policy, bootstrap)
	require.NoError(t, target.Start())
	record, err := target.Cluster().Store("policy").Get(context.Background(), "durable")
	require.NoError(t, err)
	require.Equal(t, revision, record.Revision)
	require.Equal(t, "before learner", string(record.Value))
}
