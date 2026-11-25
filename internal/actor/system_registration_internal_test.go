package actor

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestSystem_RegistrationAutomaticAndRecovery(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	s := coordinationTestSystem(t, o)
	require.NoError(t, s.Start())
	var revision uint64
	require.Eventually(t, func() bool {
		status, err := s.CoordinationStatus(time.Second).Result()
		if err == nil {
			revision = status.RegistrationRevision
		}
		return revision > 0
	}, 3*time.Second, 5*time.Millisecond)
	request, err := clusterstore.RegisterMembersCommand(0, []clusterstore.RegisteredMember{{ID: 1, Address: address}})
	require.NoError(t, err)
	result, err := s.Ask(s.coordinationRef, clusterstore.RaftRuntimeLocalGet{Key: request.Key}, time.Second).Result()
	require.NoError(t, err)
	record := result.(clusterstore.RaftRuntimeRecord)
	require.Equal(t, request.Value, record.Value)
	require.Equal(t, revision, record.Revision)
	require.NoError(t, s.Stop(3*time.Second))
	o.Create = false
	recovered := coordinationTestSystem(t, o)
	require.NoError(t, recovered.Start())
	status, err := recovered.CoordinationStatus(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, revision, status.RegistrationRevision, "恢复不重新分配登记版本")
	before := status.Applied
	waitCoordinationLeader(t, recovered)
	status, err = recovered.CoordinationStatus(time.Second).Result()
	require.NoError(t, err)
	require.Equal(t, revision, status.RegistrationRevision)
	require.GreaterOrEqual(t, status.Applied, before)
}

func TestSystem_RegistrationAddressMismatchRejected(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
	o.Members[2] = admissionSystemAddress(t)
	s := coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterCoordinationLearners(2)))
	require.NoError(t, s.Start())
	require.NoError(t, s.Stop(3*time.Second))
	o.Create = false
	original := o.Members[2]
	o.Members[2] = admissionSystemAddress(t)
	wrong := coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterCoordinationLearners(2)))
	require.ErrorIs(t, wrong.Start(), clusterstore.ErrRaftIdentity, "远端地址误配也须在恢复时拒绝")
	o.Members[2] = original
	recovered := coordinationTestSystem(t, o, vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterCoordinationLearners(2)))
	require.NoError(t, recovered.Start(), "失败恢复须释放监听和WAL锁，保留原始内容")
}
