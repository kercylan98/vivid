package clusterstore

import (
	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestCoordinationLearnerRequest_Validate(t *testing.T) {
	require.NoError(t, (CoordinationLearnerRequest{ID: 2, Address: "127.0.0.1:9002"}).Validate())
	for _, request := range []CoordinationLearnerRequest{
		{Address: "127.0.0.1:9002"}, {ID: 2}, {ID: 2, Address: "0.0.0.0:9002"},
		{ID: 2, Address: "127.0.0.1:9002", Timeout: -1},
	} {
		require.ErrorIs(t, request.Validate(), vivid.ErrorIllegalArgument)
	}
}

func TestCoordinationLearnerAdmission_Validate(t *testing.T) {
	r := CoordinationLearnerAdmission{ID: 2, ReservationRevision: 3, ExpectedVersion: 1}
	require.NoError(t, r.Validate())
	for _, change := range []func(*CoordinationLearnerAdmission){
		func(r *CoordinationLearnerAdmission) { r.ID = 0 },
		func(r *CoordinationLearnerAdmission) { r.ReservationRevision = 0 },
		func(r *CoordinationLearnerAdmission) { r.ExpectedVersion = 0 },
		func(r *CoordinationLearnerAdmission) { r.Timeout = -1 },
	} {
		invalid := r
		change(&invalid)
		require.ErrorIs(t, invalid.Validate(), vivid.ErrorIllegalArgument)
	}
}
