package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func bootstrapSource(t testing.TB) (*RaftNode, *Store, RaftConfig) {
	t.Helper()
	initial, err := normalizeRaftConfig(RaftConfig{GroupID: "bootstrap", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-a:9101"}}})
	require.NoError(t, err)
	source, err := newRaftNode(&memoryRaftStorage{config: initial})
	require.NoError(t, err)
	_, err = source.Campaign()
	require.NoError(t, err)
	command := memberRegistration(t, 0, initial.Registration[0], RegisteredMember{ID: 4, Address: "node-d:9104"})
	proposeCommand(t, source, command)
	store, err := replayRaftStore(source, &Store{}, nil)
	require.NoError(t, err)
	config, err := store.PrepareRaftBootstrap(initial, 4)
	require.NoError(t, err)
	return source, store, config
}

func TestRaftBootstrap_IdentityAndPreparation(t *testing.T) {
	source, store, config := bootstrapSource(t)
	require.EqualValues(t, 2, config.Bootstrap.Revision)
	require.Equal(t, "node-d:9104", config.Bootstrap.Address)
	group, err := RaftControlGroup(config)
	require.NoError(t, err)
	require.Equal(t, source.cluster, group, "接收副本使用原组锚点，不把自身伪造为初始Learner")
	require.False(t, config.member(4))
	canonical, err := normalizeRaftConfig(config)
	require.NoError(t, err)
	config.Bootstrap.Address = "changed:9104"
	require.Equal(t, "node-d:9104", canonical.Bootstrap.Address)
	for _, id := range []uint64{0, 1, 8} {
		_, err := store.PrepareRaftBootstrap(source.config, id)
		require.ErrorIs(t, err, ErrInvalidRaftBootstrap)
	}
	var empty Store
	_, err = empty.PrepareRaftBootstrap(source.config, 4)
	require.ErrorIs(t, err, ErrInvalidRaftBootstrap)
	_, err = store.PrepareRaftBootstrap(canonical, 5)
	require.ErrorIs(t, err, ErrInvalidRaftBootstrap)
	for _, mutate := range []func(*RaftConfig){
		func(c *RaftConfig) { c.Bootstrap.Revision = 0 },
		func(c *RaftConfig) { c.Bootstrap.Digest = [sha256.Size]byte{} },
		func(c *RaftConfig) { c.Bootstrap.Address = "node-a:9101" },
		func(c *RaftConfig) { c.Registration = nil },
		func(c *RaftConfig) { c.NodeID = 1 },
	} {
		copy, err := normalizeRaftConfig(canonical)
		require.NoError(t, err)
		mutate(&copy)
		_, err = normalizeRaftConfig(copy)
		require.Error(t, err)
	}
	data := encodeRaftConfig(canonical)
	require.True(t, validRaftConfigRecord(data))
	for size := range len(data) {
		require.False(t, validRaftConfigRecord(data[:size]))
	}
	for _, mutate := range []func([]byte){
		func(data []byte) { binary.LittleEndian.PutUint16(data[len(data)-2:], 65535) },
		func(data []byte) { data[8] = raftRegisteredConfigRecord },
		func(data []byte) { data[len(data)-3] = 255 },
	} {
		copy := bytes.Clone(data)
		mutate(copy)
		require.False(t, validRaftConfigRecord(copy))
	}
}

func TestRaftBootstrap_ReceiveWALAndRemainNonvoting(t *testing.T) {
	source, _, config := bootstrapSource(t)
	path := filepath.Join(t.TempDir(), "joining.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	status, err := node.Status()
	require.NoError(t, err)
	require.True(t, status.Bootstrapping)
	require.False(t, status.Removed)
	require.False(t, status.Learner)
	_, err = node.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftVoteResponse, RaftReadRequest, RaftReadResponse} {
		message := RaftMessage{Cluster: source.cluster, Type: kind, From: 1, To: 4, Term: 20}
		if kind == RaftReadRequest || kind == RaftReadResponse {
			message.Request, message.Index = 1, 1
		}
		require.True(t, validRaftMessage(message), "先证明除待接纳权限外请求格式有效")
		_, err := node.Step(message)
		require.ErrorIs(t, err, ErrInvalidRaftMessage)
		require.Zero(t, node.hard.Term)
		require.Zero(t, node.termHint)
	}
	require.ErrorIs(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Vote: 1}}), ErrInvalidRaftUpdate)
	entries, err := source.Committed(0)
	require.NoError(t, err)
	message := RaftMessage{Cluster: source.cluster, Type: RaftAppendRequest, From: 1, To: 4, Term: 1, Request: 1, Commit: 2, Entries: entries}
	wrong := message
	wrong.Cluster[0] ^= 1
	_, err = node.Step(wrong)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.Zero(t, node.hard.Term)
	write, err := node.prepareIncoming(message)
	require.NoError(t, err)
	write.persist()
	require.Zero(t, node.hard.Commit)
	out, err := node.advanceIncoming(write)
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.EqualValues(t, 2, out[0].Match)
	require.Zero(t, node.hard.Vote)
	store, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, store.Index())
	require.NoError(t, node.Compact(store.Snapshot()))
	require.NoError(t, storage.Close())
	wrongConfig, err := normalizeRaftConfig(config)
	require.NoError(t, err)
	wrongConfig.Bootstrap.Revision++
	rejected, err := OpenRaftStorage(path, wrongConfig)
	require.ErrorIs(t, err, ErrRaftIdentity)
	require.Nil(t, rejected)
	wrongConfig, err = normalizeRaftConfig(config)
	require.NoError(t, err)
	wrongConfig.Bootstrap.Digest[0] ^= 1
	rejected, err = OpenRaftStorage(path, wrongConfig)
	require.ErrorIs(t, err, ErrRaftIdentity)
	require.Nil(t, rejected)
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	node, err = NewRaftNode(storage)
	require.NoError(t, err)
	restored, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.Equal(t, store.Snapshot(), restored.Snapshot())
	_, err = node.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter, "收到登记和重启都不能自动获得投票权")
}

func TestRaftBootstrap_SnapshotAndAdmissionAnchor(t *testing.T) {
	source, store, config := bootstrapSource(t)
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "joining.wal"), config)
	require.NoError(t, err)
	defer storage.Close()
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	message := RaftMessage{Cluster: source.cluster, Type: RaftSnapshotRequest, From: 1, To: 4, Term: 1, Request: 1, Index: 2, LogTerm: 1, Snapshot: &RaftSnapshot{Index: 2, Term: 1, Data: store.Snapshot()}}
	out, err := node.Step(message)
	require.NoError(t, err)
	require.EqualValues(t, 2, out[0].Match)
	_, err = replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	// 格式合法但缺少引导版本及目标的快照，必须在安装前拒绝，不能覆盖当前状态。
	var invalid Store
	require.True(t, apply(t, &invalid, Command{}).Applied)
	require.True(t, apply(t, &invalid, Command{}).Applied)
	require.True(t, apply(t, &invalid, Command{}).Applied)
	before := raftJournalImage(t, storage)
	require.ErrorIs(t, storage.InstallSnapshot(RaftSnapshot{Index: 3, Term: 1, Data: invalid.Snapshot()}), ErrRaftIdentity)
	require.Equal(t, before, raftJournalImage(t, storage))
	wrong, err := normalizeRaftConfig(config)
	require.NoError(t, err)
	wrong.Bootstrap.Digest[0] ^= 1
	require.ErrorIs(t, checkStoreRegistration(wrong, store), ErrRaftIdentity)
}

func TestRaftBootstrap_ChunkedSnapshotStaysNonvoting(t *testing.T) {
	source, store, config := bootstrapSource(t)
	proposeCommand(t, source, Command{Operation: Put, Key: "large", Value: bytes.Repeat([]byte("v"), maxValueBytes)})
	store, err := replayRaftStore(source, store, nil)
	require.NoError(t, err)
	data := store.Snapshot()
	storage, err := CreateRaftStorage(filepath.Join(t.TempDir(), "joining.wal"), config)
	require.NoError(t, err)
	defer storage.Close()
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	receiver, err := NewRaftSnapshotTransfer(node, budget)
	require.NoError(t, err)
	defer receiver.Close()
	id := SnapshotTransferID{Cluster: source.cluster, Session: [16]byte{1}, Digest: sha256.Sum256(data), From: 1, To: 4, Term: 1, Request: 1, Index: store.Index(), LogTerm: 1, Size: uint64(len(data))}
	for offset := 0; offset < len(data); offset += SnapshotChunkBytes {
		end := min(offset+SnapshotChunkBytes, len(data))
		wire, err := EncodeSnapshotPacket(SnapshotPacket{ID: id, Type: SnapshotChunk, Offset: uint64(offset), Data: data[offset:end]})
		require.NoError(t, err)
		packet, err := DecodeSnapshotPacket(wire)
		require.NoError(t, err)
		frame, messages, err := receiver.Step(packet, time.Now())
		require.NoError(t, err)
		require.Empty(t, messages)
		ack := decodeTransferFrame(t, frame)
		require.Equal(t, end == len(data), ack.Done)
		if !ack.Done {
			require.Zero(t, node.hard.Commit)
		}
		frame.Release()
	}
	restored, err := replayRaftStore(node, &Store{}, nil)
	require.NoError(t, err)
	require.Equal(t, store.Snapshot(), restored.Snapshot())
	_, err = node.Campaign()
	require.ErrorIs(t, err, ErrRaftNotVoter)
	require.Zero(t, node.hard.Vote)
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}

// BenchmarkRaftBootstrap_Prepare 只测从已应用登记准备身份，不含WAL、网络或复制接纳。
func BenchmarkRaftBootstrap_Prepare(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			initial := RaftConfig{GroupID: "bootstrap-bench", NodeID: 1, Voters: []uint64{1}, Registration: []RegisteredMember{{ID: 1, Address: "node-1:9101"}}}
			members := []RegisteredMember{initial.Registration[0]}
			for id := 2; id <= count; id++ {
				members = append(members, RegisteredMember{ID: uint64(id), Address: fmt.Sprintf("node-%d:9101", id)})
			}
			var store Store
			command := memberRegistration(b, 0, members...)
			_, err := store.Apply(1, command)
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				config, err := store.PrepareRaftBootstrap(initial, uint64(count))
				if err != nil || config.Bootstrap == nil {
					b.Fatal(err)
				}
			}
		})
	}
}
