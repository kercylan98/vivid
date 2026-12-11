package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestRaftMemberRegistration_TCPAndRecovery(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	leader := n.leader(t, 1, 2, 3)
	system := newRemoteControlSystem(t, n, nil)
	client, err := newRaftControlClient(system, clusterstore.RaftConfig{GroupID: "runtime", NodeID: 1, Voters: []uint64{1, 2, 3}}, n.refs)
	require.NoError(t, err)
	members := make([]clusterstore.RegisteredMember, 0, 4)
	for id := uint64(1); id <= 3; id++ {
		members = append(members, clusterstore.RegisteredMember{ID: id, Address: n.refs[id].GetAddress()})
	}
	members = append(members, clusterstore.RegisteredMember{ID: 8, Address: "future-member:9108"})
	command, err := clusterstore.RegisterMembersCommand(0, members)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := client.call(ctx, clusterstore.RaftControlExecute, command, "")
	require.NoError(t, err)
	require.NoError(t, response.Err())
	require.True(t, response.Execution().Result.Applied)
	n.committed(t, response.Index, 1, 2, 3)
	for id := uint64(1); id <= 3; id++ {
		record := n.get(t, id, command.Key)
		require.Equal(t, command.Value, record.Value)
		require.Equal(t, response.Index, record.Revision)
		require.EqualValues(t, 1, n.status(t, id).ConfigurationVersion, "登记不能更改投票配置")
	}
	conflict, err := clusterstore.RegisterMembersCommand(response.Revision, members[:3])
	require.NoError(t, err)
	rejected, err := client.call(ctx, clusterstore.RaftControlExecute, conflict, "")
	require.NoError(t, err)
	require.NoError(t, rejected.Err(), "这是已提交命令的确定执行结果，不是传输或接纳失败")
	require.ErrorIs(t, rejected.Execution().Result.Err, clusterstore.ErrMemberRegistrationConflict)
	require.False(t, rejected.Applied)
	read, err := client.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, command.Key)
	require.NoError(t, err)
	require.NoError(t, read.Err())
	require.Equal(t, command.Value, read.Value)
	require.Equal(t, response.Revision, read.Revision)
	follower := uint64(1)
	if follower == leader {
		follower = 2
	}
	require.NoError(t, n.systems[follower].Stop(3*time.Second))
	n.start(t, follower, false)
	n.committed(t, response.Index, follower)
	record := n.get(t, follower, command.Key)
	require.Equal(t, command.Value, record.Value)
	require.Equal(t, response.Revision, record.Revision)
}

func TestRaftMemberRegistration_AnchoredPublicationAndRecovery(t *testing.T) {
	n := newRaftRuntimeConfigurationAnchored(t, false, nil, clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}}, true)
	leader := n.leader(t, 1, 2, 3)
	require.Eventually(t, func() bool { return n.status(t, leader).RegistrationRevision != 0 }, 3*time.Second, 5*time.Millisecond)
	system := newRemoteControlSystem(t, n, nil)
	config := n.config
	config.NodeID = 1
	client, err := newRaftControlClient(system, config, n.refs)
	require.NoError(t, err)
	initial, err := clusterstore.RegisterMembersCommand(0, config.Registration)
	require.NoError(t, err)
	previous := n.get(t, leader, initial.Key)
	members := append([]clusterstore.RegisteredMember(nil), config.Registration...)
	members = append(members, clusterstore.RegisteredMember{ID: 8, Address: "[2001:db8::8]:9108"})
	command, err := clusterstore.RegisterMembersCommand(previous.Revision, members)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := client.call(ctx, clusterstore.RaftControlExecute, command, "")
	require.NoError(t, err)
	require.NoError(t, response.Err())
	require.NoError(t, response.Execution().Result.Err)
	require.True(t, response.Applied)
	n.committed(t, response.Index, 1, 2, 3)
	for id := uint64(1); id <= 3; id++ {
		status := n.status(t, id)
		require.Equal(t, response.Index, status.RegistrationRevision, "真实系统须完成全部引用构造才发布登记版本")
		require.EqualValues(t, 1, status.ConfigurationVersion)
		record := n.get(t, id, command.Key)
		require.Equal(t, command.Value, record.Value)
	}
	follower := uint64(1)
	if follower == leader {
		follower = 2
	}
	result, err := n.systems[follower].Ask(n.refs[follower], clusterstore.RaftRuntimeCompact{}, time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeResult).Err)
	require.NoError(t, n.systems[follower].Stop(3*time.Second))
	n.start(t, follower, false)
	status := n.status(t, follower)
	require.Equal(t, response.Index, status.RegistrationRevision, "从原初始地址表及已提交快照重建新增引用")
	change, err := n.systems[leader].Ask(n.refs[leader], clusterstore.RaftRuntimeChangeConfiguration{ExpectedVersion: 1, Voters: []uint64{1, 2, 3}, Learners: []uint64{8}}, time.Second).Result()
	require.NoError(t, err)
	require.ErrorIs(t, change.(clusterstore.RaftRuntimeConfigurationResult).Err, clusterstore.ErrRaftConfigurationUnsupported, "已有联络引用不等于允许新成员加入")
}
