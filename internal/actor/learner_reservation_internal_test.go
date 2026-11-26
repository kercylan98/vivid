package actor

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestLearnerReservation_TCPCommitAndRestart(t *testing.T) {
	address, clientAddress := admissionSystemAddress(t), admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), address)
	source := coordinationTestSystem(t, o)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	var registration uint64
	require.Eventually(t, func() bool {
		status, err := source.CoordinationStatus(time.Second).Result()
		if err == nil {
			registration = status.RegistrationRevision
		}
		return registration != 0
	}, 3*time.Second, 5*time.Millisecond)
	register, err := clusterstore.RegisterMembersCommand(registration, []clusterstore.RegisteredMember{{ID: 1, Address: address}, {ID: 4, Address: clientAddress}})
	require.NoError(t, err)
	result, err := source.Ask(source.coordinationRef, clusterstore.RaftRuntimeExecute{Command: register}, time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeExecution).Err)
	require.True(t, result.(clusterstore.RaftRuntimeExecution).Result.Applied)
	result, err = source.Ask(source.coordinationRef, clusterstore.RaftRuntimeLocalLog{}, time.Second).Result()
	require.NoError(t, err)
	log := result.(clusterstore.RaftRuntimeLog)
	require.NoError(t, log.Err)
	var store clusterstore.Store
	for _, entry := range log.Entries {
		command, err := clusterstore.DecodeCommand(entry.Data)
		require.NoError(t, err)
		_, err = store.Apply(entry.Index, command)
		require.NoError(t, err)
	}
	initial := coordinationInitialConfig(source.options.ClusterOptions, 1)
	command, err := store.PrepareLearnerReservation(initial, 4)
	require.NoError(t, err)
	group, err := clusterstore.RaftControlGroup(initial)
	require.NoError(t, err)
	client := publicVirtualSystem(t, clientAddress)
	remote, err := NewRef(address, "/@coordination")
	require.NoError(t, err)
	execute := func(command clusterstore.Command) clusterstore.RaftRuntimeExecution {
		result, err := client.Ask(remote, &clusterstore.RaftControlRequest{Group: group, Node: 1, Operation: clusterstore.RaftControlExecute, Command: command, Timeout: time.Second}, 2*time.Second).Result()
		require.NoError(t, err)
		response := result.(*clusterstore.RaftControlResponse)
		require.NoError(t, response.Err())
		return response.Execution()
	}
	first := execute(command)
	require.NoError(t, first.Err)
	require.True(t, first.Result.Applied)
	require.NoError(t, first.Result.Err)
	duplicate := execute(command)
	require.NoError(t, duplicate.Err)
	require.NoError(t, duplicate.Result.Err)
	require.False(t, duplicate.Result.Applied)
	require.Equal(t, first.Index, duplicate.Result.Revision)
	// 相同目标的新登记版本不能覆盖首次预留，错误原因须穿过真实Codec/TCP保留。
	register.ExpectedRevision = first.Index - 1
	registered := execute(register)
	require.True(t, registered.Result.Applied)
	_, err = store.Apply(store.Index()+1, command)
	require.NoError(t, err)
	_, err = store.Apply(store.Index()+1, command)
	require.NoError(t, err)
	_, err = store.Apply(store.Index()+1, register)
	require.NoError(t, err)
	newCommand, err := store.PrepareLearnerReservation(initial, 4)
	require.NoError(t, err)
	conflict := execute(newCommand)
	require.NoError(t, conflict.Err)
	require.ErrorIs(t, conflict.Result.Err, clusterstore.ErrLearnerReservationConflict)
	require.False(t, conflict.Result.Applied)
	require.Equal(t, first.Index, conflict.Result.Revision)
	result, err = source.Ask(source.coordinationRef, clusterstore.RaftRuntimeCompact{}, time.Second).Result()
	require.NoError(t, err)
	require.NoError(t, result.(clusterstore.RaftRuntimeResult).Err)
	require.NoError(t, source.Stop(3*time.Second))
	o.Create = false
	source = coordinationTestSystem(t, o)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	remote, err = NewRef(address, "/@coordination")
	require.NoError(t, err)
	result, err = client.Ask(remote, &clusterstore.RaftControlRequest{Group: group, Node: 1, Operation: clusterstore.RaftControlGet, Key: command.Key, Timeout: time.Second}, 2*time.Second).Result()
	require.NoError(t, err)
	record := result.(*clusterstore.RaftControlResponse).Record()
	require.NoError(t, record.Err)
	require.True(t, record.Exists)
	require.Equal(t, first.Index, record.Revision)
	require.True(t, bytes.Equal(command.Value, record.Value))
	configuration, err := source.CoordinationConfiguration(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, []uint64{1}, configuration.Stable.Voters)
	require.Empty(t, configuration.Stable.Learners, "预留提交和恢复不授予Learner资格")
}
