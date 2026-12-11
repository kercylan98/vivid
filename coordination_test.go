package vivid_test

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestCoordinationOptions_ValidateAndSnapshot(t *testing.T) {
	valid := vivid.ClusterCoordinationOptions{NodeID: 1, Path: "node.wal"}
	require.NoError(t, valid.Validate())
	require.Zero(t, valid.HeartbeatInterval)
	for _, change := range []func(*vivid.ClusterCoordinationOptions){
		func(o *vivid.ClusterCoordinationOptions) { o.NodeID = 0 },
		func(o *vivid.ClusterCoordinationOptions) { o.Path = "" },
		func(o *vivid.ClusterCoordinationOptions) { o.HeartbeatInterval = -1 },
		func(o *vivid.ClusterCoordinationOptions) { o.ElectionMin = time.Millisecond },
		func(o *vivid.ClusterCoordinationOptions) { o.ElectionMax = time.Second },
	} {
		o := valid
		change(&o)
		require.ErrorIs(t, o.Validate(), vivid.ErrorIllegalArgument)
	}
	option := vivid.WithActorSystemClusterCoordination(valid)
	valid.Path = "later.wal"
	first := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("owners"),
		vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "127.0.0.1:9000"}), option)
	require.NoError(t, first.Validate())
	require.Equal(t, "node.wal", first.Coordination.Path)
	require.Equal(t, 100*time.Millisecond, first.Coordination.HeartbeatInterval)
	first.Coordination.NodeID = 2
	require.ErrorIs(t, first.Validate(), vivid.ErrorIllegalArgument)
}

func TestCoordinationLearners_ValidateAndSnapshot(t *testing.T) {
	ids := []uint64{3}
	option := vivid.WithActorSystemClusterCoordinationLearners(ids...)
	ids[0] = 1
	build := func() *vivid.ActorSystemClusterOptions {
		return vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("roles"),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "127.0.0.1:9001", 2: "127.0.0.1:9002", 3: "127.0.0.1:9003"}), option)
	}
	first, second := build(), build()
	require.NoError(t, first.Validate())
	require.Equal(t, []uint64{3}, first.CoordinationLearners)
	first.CoordinationLearners[0] = 2
	require.Equal(t, []uint64{3}, second.CoordinationLearners)
	for _, invalid := range [][]uint64{{0}, {4}, {3, 3}, {1, 2, 3}} {
		o := build()
		o.CoordinationLearners = invalid
		require.ErrorIs(t, o.Validate(), vivid.ErrorIllegalArgument)
	}
	withoutMembers := vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("roles"), option)
	require.ErrorIs(t, withoutMembers.Validate(), vivid.ErrorIllegalArgument)
}

func TestCoordinationChange_Validate(t *testing.T) {
	valid := vivid.CoordinationConfigurationChange{ExpectedVersion: 1, Voters: []uint64{2, 1}, Learners: []uint64{3}}
	require.NoError(t, valid.Validate())
	require.Equal(t, []uint64{2, 1}, valid.Voters)
	for _, change := range []func(*vivid.CoordinationConfigurationChange){
		func(c *vivid.CoordinationConfigurationChange) { c.ExpectedVersion = 0 },
		func(c *vivid.CoordinationConfigurationChange) { c.Timeout = -1 },
		func(c *vivid.CoordinationConfigurationChange) { c.Voters = nil },
		func(c *vivid.CoordinationConfigurationChange) { c.Voters = []uint64{0} },
		func(c *vivid.CoordinationConfigurationChange) { c.Voters = []uint64{1, 1} },
		func(c *vivid.CoordinationConfigurationChange) { c.Learners = []uint64{1} },
		func(c *vivid.CoordinationConfigurationChange) { c.Learners = make([]uint64, 256) },
	} {
		copy := valid
		change(&copy)
		require.ErrorIs(t, copy.Validate(), vivid.ErrorIllegalArgument)
	}
}

func TestCoordinationBootstrap_ValidateAndSnapshot(t *testing.T) {
	bootstrap := vivid.CoordinationBootstrap{ClusterName: "owners", NodeID: 2, Address: "127.0.0.1:9002", Revision: 3, Digest: [32]byte{1}}
	option := vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{NodeID: 2, Path: "node.wal", Bootstrap: &bootstrap})
	build := func() *vivid.ActorSystemClusterOptions {
		return vivid.NewActorSystemClusterOptions(vivid.WithActorSystemClusterName("owners"),
			vivid.WithActorSystemClusterCoordinationMembers(map[uint64]string{1: "127.0.0.1:9001"}), option)
	}
	bootstrap.Address = "later:9002"
	first, second := build(), build()
	require.NoError(t, first.Validate())
	require.Equal(t, "127.0.0.1:9002", first.Coordination.Bootstrap.Address)
	first.Coordination.Bootstrap.Address = "another:9002"
	require.Equal(t, "127.0.0.1:9002", second.Coordination.Bootstrap.Address)
	for _, change := range []func(*vivid.ActorSystemClusterOptions){
		func(o *vivid.ActorSystemClusterOptions) { o.Coordination.Bootstrap = nil },
		func(o *vivid.ActorSystemClusterOptions) { o.Coordination.Bootstrap.ClusterName = "other" },
		func(o *vivid.ActorSystemClusterOptions) { o.Coordination.Bootstrap.NodeID = 3 },
		func(o *vivid.ActorSystemClusterOptions) { o.Coordination.Bootstrap.Revision = 0 },
		func(o *vivid.ActorSystemClusterOptions) { o.Coordination.Bootstrap.Digest = [32]byte{} },
		func(o *vivid.ActorSystemClusterOptions) { o.Coordination.Bootstrap.Address = "0.0.0.0:9002" },
		func(o *vivid.ActorSystemClusterOptions) { o.Coordination.Bootstrap.Address = "127.0.0.1:9001" },
		func(o *vivid.ActorSystemClusterOptions) { o.CoordinationMembers[2] = "127.0.0.1:9002" },
	} {
		o := build()
		change(o)
		require.ErrorIs(t, o.Validate(), vivid.ErrorIllegalArgument)
	}
}

func TestCoordinationLearnerRequest_Validate(t *testing.T) {
	require.NoError(t, (vivid.CoordinationLearnerRequest{ID: 2, Address: "127.0.0.1:9002"}).Validate())
	for _, request := range []vivid.CoordinationLearnerRequest{
		{Address: "127.0.0.1:9002"}, {ID: 2}, {ID: 2, Address: "0.0.0.0:9002"},
		{ID: 2, Address: "127.0.0.1:9002", Timeout: -1},
	} {
		require.ErrorIs(t, request.Validate(), vivid.ErrorIllegalArgument)
	}
}

func TestCoordinationLearnerAdmission_Validate(t *testing.T) {
	r := vivid.CoordinationLearnerAdmission{ID: 2, ReservationRevision: 3, ExpectedVersion: 1}
	require.NoError(t, r.Validate())
	for _, change := range []func(*vivid.CoordinationLearnerAdmission){
		func(r *vivid.CoordinationLearnerAdmission) { r.ID = 0 },
		func(r *vivid.CoordinationLearnerAdmission) { r.ReservationRevision = 0 },
		func(r *vivid.CoordinationLearnerAdmission) { r.ExpectedVersion = 0 },
		func(r *vivid.CoordinationLearnerAdmission) { r.Timeout = -1 },
	} {
		invalid := r
		change(&invalid)
		require.ErrorIs(t, invalid.Validate(), vivid.ErrorIllegalArgument)
	}
}
