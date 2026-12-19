package actor

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestSystem_RaftLearnerRecoveryAndQuorum(t *testing.T) {
	// 实盘恢复与业务提交使用常规集成时序；快速竞选仅用于独立的角色禁选验证。
	n := newRaftRuntimeConfiguration(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2}, Learners: []uint64{3}})
	leader := n.leader(t, 1, 2)
	index := n.propose(t, leader, "initial")
	n.committed(t, index, 1, 2, 3)
	require.True(t, n.status(t, 3).Learner)
	other := uint64(3) - leader
	n.partition(other)
	result, err := n.systems[leader].Ask(n.refs[leader], clusterstore.RaftRuntimeExecute{
		Command: clusterstore.Command{Operation: clusterstore.Put, Key: "pending", Value: []byte("pending")}, Timeout: 200 * time.Millisecond,
	}, 2*time.Second).Result()
	require.NoError(t, err)
	unknown := result.(clusterstore.RaftRuntimeExecution)
	require.ErrorIs(t, unknown.Err, clusterstore.ErrRaftOutcomeUnknown)
	require.Eventually(t, func() bool { return n.status(t, 3).LastIndex >= unknown.Index }, 3*time.Second, 10*time.Millisecond)
	require.Less(t, n.status(t, leader).Commit, unknown.Index, "Leader 与 Learner 不构成多数派")
	require.False(t, n.get(t, 3, "pending").Exists)
	n.partition()
	// 恢复链路后旧 Leader 仍可能换届；未知结果的 Put 可能已经生效，后续 CAS 冲突也证明重试日志已提交。
	require.Eventually(t, func() bool {
		leader = n.leader(t, 1, 2)
		executed := n.execute(t, leader, clusterstore.Command{Operation: clusterstore.Put, Key: "recovered", Value: []byte("recovered")})
		if executed.Err != nil || executed.Result.Err != nil {
			return false
		}
		index = executed.Index
		return true
	}, 8*time.Second, 20*time.Millisecond)
	n.committed(t, index, 1, 2, 3)
	require.Equal(t, []byte("recovered"), n.get(t, 3, "recovered").Value)
	// 停止实例后使用原 WAL 恢复，取得新实例引用再读取本地结果。
	require.NoError(t, n.systems[3].Stop(3*time.Second))
	delete(n.systems, 3)
	n.start(t, 3, false)
	n.committed(t, index, 3)
	require.True(t, n.status(t, 3).Learner)
	require.Equal(t, []byte("recovered"), n.get(t, 3, "recovered").Value)
	n.partition(3)
	index = n.propose(t, n.leader(t, 1, 2), "without-learner")
	n.committed(t, index, 1, 2)
	n.partition()
	n.committed(t, index, 3)
	require.Equal(t, []byte("without-learner"), n.get(t, 3, "without-learner").Value)
}

func TestSystem_RaftLearnerDoesNotCampaignWhenIsolated(t *testing.T) {
	n := newRaftRuntimeConfigurationTuned(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2}, Learners: []uint64{3}}, false, tuneFastRaftRuntime)
	leader := n.leader(t, 1, 2)
	index := n.status(t, leader).Commit
	n.committed(t, index, 3)
	require.NoError(t, n.systems[3].Stop(3*time.Second))
	delete(n.systems, 3)
	n.start(t, 3, false)
	n.committed(t, index, 3)
	n.partition(3)
	term := n.status(t, 3).Term
	// 覆盖最长竞选等待的两个周期；只观察角色，不在快速窗口中断言业务写入一定成功。
	require.Never(t, func() bool {
		status := n.status(t, 3)
		return status.Role != clusterstore.RaftFollower || status.Term != term || !status.Learner
	}, time.Second, 20*time.Millisecond)
}
