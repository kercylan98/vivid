package actor

import (
	"github.com/kercylan98/vivid/internal/clusterstore"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestSystem_CoordinationLearnerLifecycle(t *testing.T) {
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), admissionSystemAddress(t))
	s := coordinationTestSystem(t, o)
	request := clusterstore.CoordinationLearnerRequest{ID: 2, Address: admissionSystemAddress(t)}
	_, err := s.prepareCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	_, err = s.coordinationLearner(2).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemNotStarted)
	require.NoError(t, s.Start())
	waitCoordinationLeader(t, s)
	for _, invalid := range []clusterstore.CoordinationLearnerRequest{{}, {ID: 2, Address: "0.0.0.0:9102"}, {ID: 2, Address: request.Address, Timeout: -1}} {
		_, err = s.prepareCoordinationLearner(invalid).Result()
		require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	}
	_, err = s.coordinationLearner(0).Result()
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	unknown, err := s.coordinationLearner(2).Result()
	require.NoError(t, err)
	require.Equal(t, clusterstore.CoordinationLearnerUnregistered, unknown.Phase)
	require.Nil(t, unknown.Bootstrap)
	require.NoError(t, s.Stop(3*time.Second))
	_, err = s.prepareCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
	_, err = s.coordinationLearner(2).Result()
	require.ErrorIs(t, err, vivid.ErrorActorSystemStopped)
	plain := NewSystem()
	require.NoError(t, plain.Start())
	defer plain.Stop(time.Second)
	_, err = plain.prepareCoordinationLearner(request).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
	_, err = plain.coordinationLearner(2).Result()
	require.ErrorIs(t, err, vivid.ErrorCoordinationNotEnabled)
}
