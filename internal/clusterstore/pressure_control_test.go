package clusterstore

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func TestPressureStoreQueue_ExcludesBypassControl(t *testing.T) {
	o, err := observability.New(observability.Options{Mode: observability.Diagnostics})
	require.NoError(t, err)
	admitted := time.Now().Add(-time.Second)
	q := &raftActorOperations{count: maxRaftOperations, bytes: 7, active: &raftOperation{request: raftOperationRequest{message: raftActorTick{}}}}
	q.queue[0] = raftOperationRequest{admitted: admitted, size: 7}
	a := &RaftActor{opts: RaftActorOptions{Observation: o, Config: RaftConfig{GroupID: "pressure", NodeID: 1, Voters: []uint64{1}}}, operations: q}
	a.publishQueuePressure()
	p := o.SnapshotSystem().Pressures[0]
	require.EqualValues(t, maxRaftOperations, p.PendingItems)
	require.EqualValues(t, maxRaftOperations, p.CapacityItems)
	require.EqualValues(t, 7, p.PendingBytes)
	require.Equal(t, admitted, p.OldestAt)
	require.True(t, p.OldestKnown)
	q.count = 1
	q.bytes = 10
	older := admitted.Add(-time.Second)
	q.active.request = raftOperationRequest{admitted: older, size: 3}
	a.publishQueuePressure()
	p = o.SnapshotSystem().Pressures[0]
	require.EqualValues(t, 2, p.PendingItems)
	require.EqualValues(t, 10, p.PendingBytes)
	require.Equal(t, older, p.OldestAt)
	q.count, q.bytes = 0, 0
	q.active.request = raftOperationRequest{message: raftActorTick{}}
	a.publishQueuePressure()
	p = o.SnapshotSystem().Pressures[0]
	require.Zero(t, p.PendingItems)
	require.Zero(t, p.PendingBytes)
	require.True(t, p.OldestAt.IsZero())
}
