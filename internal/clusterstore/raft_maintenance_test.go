package clusterstore

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVirtualState_CompactAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.wal")
	config := RaftConfig{GroupID: "restore", NodeID: 1, Voters: []uint64{1}}
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = storage.Close() })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	driver := &RaftActor{node: node, storage: storage, store: new(Store)}
	commit := func(cmd Command, err error) uint64 {
		t.Helper()
		require.NoError(t, err)
		data, err := EncodeCommand(cmd)
		require.NoError(t, err)
		index, _, err := node.Propose(data)
		require.NoError(t, err)
		driver.store, err = replayRaftStore(node, driver.store, nil)
		require.NoError(t, err)
		driver.applied = driver.store.Index()
		record, ok := driver.store.Get(cmd.Key)
		require.True(t, ok)
		require.Equal(t, index, record.Revision)
		return index
	}
	owner, err := NewVirtualOwner("host.example:9000")
	require.NoError(t, err)
	commit((VirtualSession{Owner: owner, FailureTimeout: time.Second}).Command())
	claim, err := ClaimVirtualOwnership("counter", "one", owner, 0)
	require.NoError(t, err)
	o := claim.ownership
	o.Generation = commit(claim.Request(0).Command, nil)
	revision := commit(VirtualStateCommand(o, 0, []byte("before")))
	require.NoError(t, driver.compactApplied())
	require.Zero(t, storage.state.baseIndex)
	// 模拟日志达到维护水位，仍使用真实的快照发布和 WAL 重放。
	storage.state.bytes = maxRaftLogBytes / 2
	require.NoError(t, driver.compactApplied())
	require.Equal(t, revision, storage.state.baseIndex)
	commit(VirtualStateCommand(o, revision, []byte("after")))
	require.NoError(t, storage.Close())
	reopened, err := OpenRaftStorage(path, config)
	require.NoError(t, err)
	defer reopened.Close()
	node, err = NewRaftNode(reopened)
	require.NoError(t, err)
	restored, err := replayRaftStore(node, new(Store), nil)
	require.NoError(t, err)
	require.Equal(t, driver.store.Snapshot(), restored.Snapshot())
}
