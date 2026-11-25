package clusterstore

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func registeredRaftConfig() RaftConfig {
	return RaftConfig{GroupID: "registered", NodeID: 1, Voters: []uint64{1}, Learners: []uint64{2}, Registration: []RegisteredMember{{ID: 2, Address: "node-b:9102"}, {ID: 1, Address: "node-a:9101"}}}
}

func TestRaftRegistration_ConfigIdentityAndOwnership(t *testing.T) {
	input := registeredRaftConfig()
	original := slices.Clone(input.Registration)
	config, err := normalizeRaftConfig(input)
	require.NoError(t, err)
	require.Equal(t, original, input.Registration)
	require.EqualValues(t, 1, config.Registration[0].ID)
	input.Registration[0].Address = "changed:9102"
	require.Equal(t, "node-b:9102", config.Registration[1].Address)
	token, err := RaftControlGroup(config)
	require.NoError(t, err)
	reordered := registeredRaftConfig()
	reordered.NodeID = 2
	slices.Reverse(reordered.Registration)
	again, err := RaftControlGroup(reordered)
	require.NoError(t, err)
	require.Equal(t, token, again)
	for _, mutate := range []func(*RaftConfig){
		func(c *RaftConfig) { c.Registration = nil },
		func(c *RaftConfig) { c.Registration[0].Address = "another:9102" },
	} {
		other := registeredRaftConfig()
		mutate(&other)
		otherToken, err := RaftControlGroup(other)
		require.NoError(t, err)
		require.NotEqual(t, token, otherToken)
	}
	for _, mutate := range []func(*RaftConfig){
		func(c *RaftConfig) { c.Registration = c.Registration[:1] },
		func(c *RaftConfig) { c.Registration[0].ID = 3 },
		func(c *RaftConfig) { c.Registration[0].Address = c.Registration[1].Address },
		func(c *RaftConfig) { c.Registration[0].Address = "0.0.0.0:9102" },
	} {
		other := registeredRaftConfig()
		mutate(&other)
		_, err := normalizeRaftConfig(other)
		require.ErrorIs(t, err, ErrInvalidRaftConfig)
	}
	encoded := encodeRaftConfig(config)
	require.True(t, validRaftConfigRecord(encoded))
	for size := range len(encoded) {
		require.False(t, validRaftConfigRecord(encoded[:size]))
	}
	require.False(t, validRaftConfigRecord(append(bytes.Clone(encoded), 0)))
}

func TestRaftRegistration_RecoveryAndCompactionIdentity(t *testing.T) {
	config := registeredRaftConfig()
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	copy := storage.Configuration()
	copy.Registration[0].Address = "changed:9101"
	require.Equal(t, "node-a:9101", storage.Configuration().Registration[0].Address)
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	proposeCommand(t, node, memberRegistration(t, 0, config.Registration...))
	store, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.NoError(t, node.Compact(store.Snapshot()))
	for _, stage := range []string{"compacted", "suffix"} {
		if stage == "suffix" {
			_, err = node.Campaign()
			require.NoError(t, err)
			proposeCommand(t, node, Command{Operation: Put, Key: "after"})
		}
		require.NoError(t, storage.Close())
		wrong := registeredRaftConfig()
		wrong.Registration[0].Address = "wrong:9102"
		rejected, err := OpenRaftStorage(path, wrong)
		require.ErrorIs(t, err, ErrRaftIdentity)
		require.Nil(t, rejected)
		storage, err = OpenRaftStorage(path, config)
		require.NoError(t, err)
		node, err = NewRaftNode(storage)
		require.NoError(t, err)
		restored, err := replayRaftStore(node, &Store{}, nil)
		require.NoError(t, err)
		members, revision, err := restored.RegisteredMembers()
		require.NoError(t, err)
		require.Equal(t, storage.Configuration().Registration, members)
		require.EqualValues(t, 2, revision)
	}
}

func TestRaftRegistration_ReplayRejectsConflictingAnchor(t *testing.T) {
	config, err := normalizeRaftConfig(registeredRaftConfig())
	require.NoError(t, err)
	disk := &memoryRaftStorage{config: config}
	node, err := newRaftNode(disk)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	command := memberRegistration(t, 0, RegisteredMember{ID: 1, Address: "wrong:9101"})
	proposeCommand(t, node, command)
	store, err := replayRaftStore(node, &Store{}, nil)
	require.ErrorIs(t, err, ErrRaftIdentity)
	require.EqualValues(t, 1, store.Index())
	_, exists := store.records[memberRegistrationKey]
	require.False(t, exists)
}

func TestRaftRegistration_AutoWaitsForPublication(t *testing.T) {
	driver, ctx, gate, _ := newOperationDriver(t)
	driver.opts.Config.Registration = []RegisteredMember{{ID: 1, Address: "node-a:9101"}}
	command := memberRegistration(t, 0, driver.opts.Config.Registration...)
	driver.registration = command.Value
	startOperations := func() {
		driver.nextOperation(ctx)
	}
	startOperations()
	waitStorageSave(t, gate.entered)
	require.Zero(t, driver.registrationRevision)
	_, exists := driver.store.records[memberRegistrationKey]
	require.False(t, exists)
	close(gate.resume)
	waitStorageSave(t, driver.operations.active.done)
	require.Zero(t, driver.registrationRevision, "Sync返回不等于Actor应用并发布")
	receiveOperation(t, driver, ctx)
	require.EqualValues(t, 2, driver.registrationRevision)
	require.Empty(t, ctx.system.box.replies, "自动登记不伪造业务请求回执")
	startOperations()
	require.Nil(t, driver.operations.active)
	last, err := driver.storage.LastIndex()
	require.NoError(t, err)
	require.EqualValues(t, 2, last, "反复驱动不能重复追加初始化登记")
}

func TestRaftRegistration_RejectsForeignAddressBeforeTerm(t *testing.T) {
	config, err := normalizeRaftConfig(registeredRaftConfig())
	require.NoError(t, err)
	node, err := newRaftNode(&memoryRaftStorage{config: config})
	require.NoError(t, err)
	other := registeredRaftConfig()
	other.Registration[0].Address = "another:9102"
	group, err := RaftControlGroup(other)
	require.NoError(t, err)
	message := RaftMessage{Cluster: group, Type: RaftAppendRequest, From: 2, To: 1, Term: 5, Request: 1}
	_, err = node.Step(message)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.Zero(t, node.hard.Term)
	require.Zero(t, node.termHint)
	message.Cluster = node.cluster
	_, err = node.Step(message)
	require.NoError(t, err, "只改变地址身份的合法消息须可接纳，不能以其他无效字段掩盖检查")
	require.EqualValues(t, 5, node.hard.Term)
}

func TestRaftRegistration_QueryOwnsAnchor(t *testing.T) {
	driver, ctx, _, _ := newOperationDriver(t)
	driver.node.config.Registration = []RegisteredMember{{ID: 1, Address: "node-a:9101"}}
	driver.configuration(ctx, false)
	result := operationReply(t, ctx).(RaftRuntimeConfiguration)
	result.Stable.Registration[0].Address = "changed:9101"
	require.Equal(t, "node-a:9101", driver.node.config.Registration[0].Address)
}

func TestRaftRegistration_SnapshotAnchorBeforePersistence(t *testing.T) {
	config := registeredRaftConfig()
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "node.wal"), config)
	require.NoError(t, err)
	defer storage.Close()
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
	var invalid Store
	command := memberRegistration(t, 0, RegisteredMember{ID: 1, Address: "wrong:9101"})
	require.True(t, apply(t, &invalid, command).Applied)
	before := raftJournalImage(t, storage)
	require.ErrorIs(t, storage.Compact(invalid.Snapshot()), ErrRaftIdentity)
	require.Equal(t, before, raftJournalImage(t, storage))
	require.True(t, apply(t, &invalid, Command{}).Applied)
	require.ErrorIs(t, storage.InstallSnapshot(RaftSnapshot{Index: 2, Term: 1, Data: invalid.Snapshot()}), ErrRaftIdentity)
	require.Equal(t, before, raftJournalImage(t, storage))
	base, _, err := storage.LogBase()
	require.NoError(t, err)
	require.Zero(t, base)
}
