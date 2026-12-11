package actor

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestSystem_CoordinationLearnerLifecycle(t *testing.T) {
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), admissionSystemAddress(t))
	s := coordinationTestSystem(t, o)
	request := vivid.CoordinationLearnerRequest{ID: 2, Address: admissionSystemAddress(t)}
	_, err := s.PrepareCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	_, err = s.CoordinationLearner(2).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, s.Start())
	waitCoordinationLeader(t, s)
	for _, invalid := range []vivid.CoordinationLearnerRequest{{}, {ID: 2, Address: "0.0.0.0:9102"}, {ID: 2, Address: request.Address, Timeout: -1}} {
		_, err = s.PrepareCoordinationLearner(invalid).Result()
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	_, err = s.CoordinationLearner(0).Result()
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	unknown, err := s.CoordinationLearner(2).Result()
	require.NoError(t, err)
	require.Equal(t, vivid.CoordinationLearnerUnregistered, unknown.Phase)
	require.Nil(t, unknown.Bootstrap)
	require.NoError(t, s.Stop(3*time.Second))
	_, err = s.PrepareCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
	_, err = s.CoordinationLearner(2).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
	plain := NewSystem()
	require.NoError(t, plain.Start())
	defer plain.Stop(time.Second)
	_, err = plain.PrepareCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
	_, err = plain.CoordinationLearner(2).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
}
