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
