package clusterstore

import (
	"errors"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestCoordinationConfiguration_ReplaceMember(t *testing.T) {
	network := knownConfigurationNetwork(t)
	leader := network.nodes[1]
	config := vivid.CoordinationConfiguration{Stable: vivid.CoordinationMembers{Version: 1, Voters: []uint64{1, 2, 3}, Learners: []uint64{4, 5}}}
	_, err := config.ReplaceMember(3, 2)
	require.ErrorIs(t, err, vivid.ErrorCoordinationConflict)
	remove, err := config.ReplaceMember(5, 4)
	require.NoError(t, err)
	require.Equal(t, []uint64{4}, remove.Learners)
	change, err := config.ReplaceMember(3, 4)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3}, config.Stable.Voters)
	require.Equal(t, []uint64{4, 5}, config.Stable.Learners)
	require.Equal(t, config.Stable.Version, change.ExpectedVersion)
	network.blocked[3] = true
	_, out, err := leader.proposeConfiguration(change.Voters, change.Learners)
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	_, out, err = leader.completeConfiguration()
	require.NoError(t, err)
	network.queue = out
	drainConfigurationNetwork(t, network)
	require.Equal(t, []uint64{1, 2, 4}, leader.quorum().incoming)
	require.True(t, leader.member(5))
	require.False(t, leader.member(3))
	_, _, err = leader.proposeConfiguration(change.Voters, []uint64{3, 5})
	require.ErrorIs(t, err, ErrRaftConfigurationConflict, "已退役的初始编号不得回加")
}

func TestCoordinationConfiguration_PublicUnknownPreservesProposal(t *testing.T) {
	driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1}, []uint64{2, 3})
	ctx.scheduler = new(electionTestScheduler)
	ctx.message = NewCoordinationChangeRequest(vivid.CoordinationConfigurationChange{ExpectedVersion: 1, Voters: []uint64{1}, Learners: []uint64{2}})
	driver.OnReceive(ctx)
	waitStorageSave(t, gate.entered)
	driver.configurationWait.deadline = time.Now().Add(-time.Second)
	ctx.message = raftActorTick{lifetime: driver.lifetime}
	driver.OnReceive(ctx)
	err := operationReply(t, ctx).(error)
	require.ErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	require.ErrorIs(t, err, vivid.ErrorCoordinationTimeout)
	var proposal *vivid.CoordinationChangeError
	require.ErrorAs(t, err, &proposal)
	require.EqualValues(t, 2, proposal.Version)
	require.EqualValues(t, 2, proposal.Index)
	require.EqualValues(t, 1, proposal.Term)
	close(gate.resume)
	finishConfigurationOperations(t, driver, ctx)
	require.EqualValues(t, 2, driver.node.configurationVersion())
	for len(ctx.system.box.replies) > 0 {
		message := operationReply(t, ctx)
		_, success := message.(vivid.CoordinationConfigurationResult)
		_, failure := message.(error)
		require.False(t, success || failure, "超时后完成不得再次回复")
	}
}

func TestCoordinationConfiguration_PublicErrors(t *testing.T) {
	for _, tc := range []struct{ cause, want error }{
		{ErrRaftNotLeader, vivid.ErrorCoordinationNotLeader},
		{ErrRaftConfigurationConflict, vivid.ErrorCoordinationConflict},
		{ErrMemberRegistrationConflict, vivid.ErrorCoordinationConflict},
		{ErrRaftConfigurationInProgress, vivid.ErrorCoordinationChangeInProgress},
		{ErrLearnerPreparationInProgress, vivid.ErrorCoordinationChangeInProgress},
		{ErrRaftLearnerNotReady, vivid.ErrorCoordinationLearnerNotReady},
		{ErrRaftConfigurationUnsupported, vivid.ErrorCoordinationMemberNotRegistered},
		{ErrRaftConfigurationTimeout, vivid.ErrorCoordinationTimeout},
		{ErrRaftExecutionTimeout, vivid.ErrorCoordinationTimeout},
		{ErrInvalidRaftConfigurationChange, vivid.ErrorIllegalArgument},
		{ErrInvalidRaftBootstrap, vivid.ErrorIllegalArgument},
		{ErrInvalidCommand, vivid.ErrorIllegalArgument},
		{ErrRaftOperationCapacity, vivid.ErrorCoordinationOverloaded},
		{ErrRaftCapacity, vivid.ErrorCoordinationOverloaded},
		{ErrRaftRuntimeClosed, vivid.ErrorCoordinationUnavailable},
	} {
		err := coordinationConfigurationError(tc.cause)
		require.ErrorIs(t, err, tc.want)
		require.NotErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
		err = coordinationConfigurationError(errors.Join(ErrRaftOutcomeUnknown, tc.cause))
		require.ErrorIs(t, err, tc.want)
		require.ErrorIs(t, err, vivid.ErrorCoordinationOutcomeUnknown)
	}
}
