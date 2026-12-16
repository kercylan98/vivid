package actor_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSystem_ClusterJoinMixedFailures(t *testing.T) {
	for _, mismatchFirst := range []bool{true, false} {
		name := "timeout_first"
		if mismatchFirst {
			name = "mismatch_first"
		}
		t.Run(name, func(t *testing.T) {
			addresses := []string{clusterTestAddress(t), clusterTestAddress(t)}
			slices.Sort(addresses)
			wrongAddress := addresses[1]
			if mismatchFirst {
				wrongAddress = addresses[0]
			}
			wrong := pendingClusterSystem(t, wrongAddress, vivid.WithActorSystemClusterName("other-cluster"))
			_, err := clusterReady(wrong, time.Second).Result()
			require.NoError(t, err)
			joiner := pendingClusterSystem(t, clusterTestAddress(t),
				vivid.WithActorSystemClusterSeeds(addresses[1], addresses[0], addresses[0]),
				vivid.WithActorSystemClusterJoinTimeout(600*time.Millisecond),
			)
			_, err = clusterReady(joiner, 3*time.Second).Result()
			require.ErrorIs(t, err, vivid.ErrorClusterJoinFailed)
			require.ErrorIs(t, err, vivid.ErrorClusterNameMismatch)
			require.ErrorIs(t, err, vivid.ErrorFutureTimeout)
			for _, address := range addresses {
				assert.Equal(t, 1, strings.Count(err.Error(), address), "去重种子及重发只保留一条最终原因")
			}
			assert.Contains(t, err.Error(), "other-cluster")
			assert.Contains(t, err.Error(), "vivid-test")
			_, repeated := clusterReady(joiner, time.Second).Result()
			assert.Same(t, err, repeated, "初始加入结果保持不变")
			snapshot, err := clusterSnapshot(joiner, time.Second).Result()
			require.NoError(t, err)
			local, found := snapshot.Member(snapshot.LocalID())
			require.True(t, found)
			assert.Equal(t, vivid.ClusterMemberStatusJoining, local.Status)
			assert.Equal(t, 1, snapshot.Len())
		})
	}
}

func TestSystem_ClusterNameMismatch(t *testing.T) {
	address := clusterTestAddress(t)
	seed := startClusterTestSystem(t, address, 0)
	joiner := pendingClusterSystem(t, clusterTestAddress(t),
		vivid.WithActorSystemClusterName("other-cluster"),
		vivid.WithActorSystemClusterSeeds(address),
		vivid.WithActorSystemClusterJoinTimeout(3*time.Second),
	)
	_, err := clusterReady(joiner, 2*time.Second).Result()
	require.ErrorIs(t, err, vivid.ErrorClusterJoinFailed)
	require.ErrorIs(t, err, vivid.ErrorClusterNameMismatch, "错误种子应明确拒绝，不等待网络超时")
	assert.NotErrorIs(t, err, vivid.ErrorFutureTimeout)
	assert.Contains(t, err.Error(), "other-cluster")
	assert.Contains(t, err.Error(), "vivid-test")
	assert.Contains(t, err.Error(), address)
	for _, system := range []vivid.ActorSystem{seed, joiner} {
		snapshot, err := clusterSnapshot(system, time.Second).Result()
		require.NoError(t, err)
		assert.Equal(t, 1, snapshot.Len(), "拒绝时双方均不能合并成员")
		local, _ := snapshot.Member(snapshot.LocalID())
		if system == joiner {
			assert.Equal(t, vivid.ClusterMemberStatusJoining, local.Status)
		}
	}
	_, err = clusterReady(joiner, time.Second).Result()
	assert.ErrorIs(t, err, vivid.ErrorClusterNameMismatch, "重复查询保留本轮初始失败原因")
}

func TestSystem_ClusterNameNextSeed(t *testing.T) {
	addresses := []string{clusterTestAddress(t), clusterTestAddress(t)}
	slices.Sort(addresses)
	wrong := pendingClusterSystem(t, addresses[0], vivid.WithActorSystemClusterName("other-cluster"))
	_, err := clusterReady(wrong, time.Second).Result()
	require.NoError(t, err)
	seed := startClusterTestSystem(t, addresses[1], 0)
	joiner := pendingClusterSystem(t, clusterTestAddress(t), vivid.WithActorSystemClusterSeeds(addresses...))
	result, err := clusterReady(joiner, 2*time.Second).Result()
	require.NoError(t, err, "名称不匹配后仍应尝试下一种子")
	assert.Equal(t, addresses[1], result.SeedAddress)
	assert.False(t, result.Bootstrapped)
	for _, system := range []vivid.ActorSystem{seed, joiner} {
		// 加入回执不等于种子端已处理后续成员变更，等待双方实际收敛。
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			snapshot, err := clusterSnapshot(system, time.Second).Result()
			if assert.NoError(check, err) {
				assert.Equal(check, 2, snapshot.Len())
			}
		}, time.Second, 5*time.Millisecond)
	}
	snapshot, err := clusterSnapshot(wrong, time.Second).Result()
	require.NoError(t, err)
	assert.Equal(t, 1, snapshot.Len(), "错误种子不能从加入或后续周期联络吸收其他组")
}
