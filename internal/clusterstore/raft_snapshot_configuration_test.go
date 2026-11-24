package clusterstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func configurationSnapshot(t testing.TB, source *RaftStorage, index, term uint64) RaftSnapshot {
	t.Helper()
	progress, err := source.configurationAt(index)
	require.NoError(t, err)
	snapshot := remoteSnapshot(index, term)
	snapshot.Data = append(raftSnapshotPrefix(index, term, encodeRaftCheckpointConfiguration(progress)), snapshot.Data...)
	return snapshot
}

func TestRaftSnapshotConfiguration_InstallAndRecover(t *testing.T) {
	source := configurationCheckpointFixture(t, filepath.Join(t.TempDir(), "source.wal"))
	defer source.Close()
	entries := raftEntries(source)
	for index := uint64(2); index <= 10; index++ {
		for _, matching := range []bool{false, true} {
			t.Run(strconv.FormatUint(index, 10)+map[bool]string{true: "/matching", false: "/beyond"}[matching], func(t *testing.T) {
				storage, path := createRaftStorage(t)
				defer func() { storage.Close() }()
				hard := RaftHardState{Term: 1, Vote: 2, Commit: 1}
				if matching {
					// 快照覆盖未提交末尾；后面保留一条普通日志，避免提前接纳完成条目。
					retained := append([]RaftEntry(nil), entries[:index]...)
					retained = append(retained, RaftEntry{Index: index + 1, Term: 1, Data: []byte("retained")})
					hard.Commit = index - 1
					require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: retained}))
				} else {
					require.NoError(t, storage.Save(RaftUpdate{HardState: hard, Entries: entries[:1]}))
				}
				snapshot := configurationSnapshot(t, source, index, 1)
				expected := bytes.Clone(snapshot.Data)
				require.NoError(t, storage.InstallSnapshot(snapshot))
				clear(snapshot.Data)
				require.Equal(t, hard.Term, storage.state.hard.Term)
				require.Equal(t, hard.Vote, storage.state.hard.Vote)
				require.Equal(t, index, storage.state.hard.Commit)
				actual, err := storage.Snapshot()
				require.NoError(t, err)
				require.Equal(t, expected, actual.Data)
				metadata, err := storage.SnapshotMetadata()
				require.NoError(t, err)
				digest, err := snapshotTransferDigest(actual)
				require.NoError(t, err)
				require.Equal(t, digest, metadata.Digest)
				require.EqualValues(t, len(expected), metadata.Size)
				before := storage.state
				require.NoError(t, storage.Close())
				storage, err = OpenRaftStorage(path, raftTestConfig())
				require.NoError(t, err)
				require.Equal(t, before, storage.state)
				_, err = NewRaftNode(storage)
				require.ErrorIs(t, err, ErrRaftConfigurationUnsupported)
				body, _, err := splitRaftSnapshot(actual)
				require.NoError(t, err)
				store, err := Restore(body)
				require.NoError(t, err)
				require.Equal(t, index, store.Index())
			})
		}
	}
}

func TestRaftSnapshotConfiguration_RejectBeforeWriting(t *testing.T) {
	source := configurationCheckpointFixture(t, filepath.Join(t.TempDir(), "source.wal"))
	defer source.Close()
	entries := raftEntries(source)
	for _, test := range []struct {
		name     string
		commit   uint64
		end      int
		index    uint64
		progress func(*raftConfigurationProgress) *raftConfigurationProgress
	}{
		{"rollback", 8, 9, 10, func(p *raftConfigurationProgress) *raftConfigurationProgress {
			q, _ := source.configurationAt(4)
			return q
		}},
		{"erase_joint", 6, 7, 10, func(p *raftConfigurationProgress) *raftConfigurationProgress {
			q, _ := source.configurationAt(4)
			return q
		}},
		{"move_joint", 6, 7, 10, func(p *raftConfigurationProgress) *raftConfigurationProgress {
			q, _ := source.configurationAt(6)
			q.jointIndex = 7
			return q
		}},
		{"change_target", 2, 3, 3, func(p *raftConfigurationProgress) *raftConfigurationProgress {
			q, _ := source.configurationAt(2)
			record, err := encodeRaftConfigurationChange(q.stable, []uint64{1, 2}, []uint64{3})
			require.NoError(t, err)
			q.pending, err = decodeRaftConfigurationChange(record)
			require.NoError(t, err)
			return q
		}},
		{"same_term_prefix", 1, 1, 1, func(p *raftConfigurationProgress) *raftConfigurationProgress { return p }},
	} {
		t.Run(test.name, func(t *testing.T) {
			storage, _ := createRaftStorage(t)
			defer storage.Close()
			require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: test.commit}, Entries: entries[:test.end]}))
			index := test.index
			if test.name == "same_term_prefix" {
				index = 2
				require.NoError(t, storage.Save(RaftUpdate{HardState: storage.state.hard, Entries: []RaftEntry{{Index: 2, Term: 1}}}))
			}
			progress, err := source.configurationAt(index)
			require.NoError(t, err)
			progress = test.progress(progress)
			snapshot := remoteSnapshot(index, 1)
			snapshot.Data = append(raftSnapshotPrefix(index, 1, encodeRaftCheckpointConfiguration(progress)), snapshot.Data...)
			before, image := storage.state, raftJournalImage(t, storage)
			require.ErrorIs(t, storage.InstallSnapshot(snapshot), ErrRaftConfigurationConflict)
			require.Equal(t, before, storage.state)
			require.Equal(t, image, raftJournalImage(t, storage))
			files, err := filepath.Glob(storage.path + ".snapshot-*")
			require.NoError(t, err)
			require.Empty(t, files, "拒绝须发生在写入业务文件之前")
		})
	}
}

func TestRaftSnapshotConfiguration_DigestAndBounds(t *testing.T) {
	source := configurationCheckpointFixture(t, filepath.Join(t.TempDir(), "source.wal"))
	defer source.Close()
	snapshot := configurationSnapshot(t, source, 2, 1)
	valid := bytes.Clone(snapshot.Data)
	digest, err := snapshotTransferDigest(snapshot)
	require.NoError(t, err)
	for _, offset := range []int{28 + 8, 28 + 40, len(valid) - 1} {
		snapshot.Data = bytes.Clone(valid)
		snapshot.Data[offset] ^= 1
		changed, err := snapshotTransferDigest(snapshot)
		require.NoError(t, err)
		require.NotEqual(t, digest, changed, "配置和业务负载均受摘要保护")
	}
	for _, mutate := range []func([]byte) []byte{
		func(b []byte) []byte { return b[:27] },
		func(b []byte) []byte { b[8]++; return b },
		func(b []byte) []byte { b[16]++; return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint32(b[24:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint32(b[24:], ^uint32(0)); return b },
	} {
		snapshot.Data = mutate(bytes.Clone(valid))
		_, _, err := splitRaftSnapshot(snapshot)
		require.ErrorIs(t, err, ErrInvalidSnapshot)
	}
	packet := SnapshotPacket{Type: SnapshotChunkAck, ID: SnapshotTransferID{Session: [16]byte{1}, From: 1, To: 2, Term: 1, Request: 1, Index: 2, LogTerm: 1, Size: maxRaftSnapshotBytes}, Done: true, Offset: maxRaftSnapshotBytes, ReceiverTerm: 1}
	_, err = EncodeSnapshotPacket(packet)
	require.NoError(t, err)
	packet.ID.Size++
	packet.Offset++
	_, err = EncodeSnapshotPacket(packet)
	require.ErrorIs(t, err, ErrInvalidSnapshotPacket)
	plain := remoteSnapshot(2, 1)
	actual, err := snapshotTransferDigest(plain)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(plain.Data), actual)
}

func TestRaftSnapshotConfiguration_FixedRuntimeRejects(t *testing.T) {
	source := configurationCheckpointFixture(t, filepath.Join(t.TempDir(), "source.wal"))
	defer source.Close()
	network := newRaftNetwork(t, 3)
	node := network.nodes[2]
	snapshot := configurationSnapshot(t, source, 2, 1)
	m := RaftMessage{Cluster: node.cluster, Type: RaftSnapshotRequest, From: 1, To: 2, Term: 9, Request: 1, Index: 2, LogTerm: 1, Snapshot: &snapshot}
	before := node.hard
	_, err := node.Step(m)
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.Equal(t, before, node.hard, "完整消息拒绝须发生在观察任期之前")
	digest, err := snapshotTransferDigest(snapshot)
	require.NoError(t, err)
	packet := SnapshotPacket{Type: SnapshotChunk, ID: SnapshotTransferID{Cluster: node.cluster, Digest: digest, Session: [16]byte{1}, From: 1, To: 2, Term: 1, Request: 1, Index: 2, LogTerm: 1, Size: uint64(len(snapshot.Data))}, Data: snapshot.Data}
	small, err := NewSnapshotTransferBudget(SnapshotTransferLimits{MaxSnapshotBytes: uint64(len(snapshot.Data) - 1)})
	require.NoError(t, err)
	limited, err := NewRaftSnapshotTransfer(node, small)
	require.NoError(t, err)
	_, _, err = limited.Step(packet, time.Now())
	require.ErrorIs(t, err, ErrSnapshotTransferCapacity, "须在分配完整配置缓冲前预留全部额度")
	require.Nil(t, limited.incoming)
	require.Equal(t, SnapshotTransferUsage{}, small.Usage())
	limited.Close()
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	transfer, err := NewRaftSnapshotTransfer(node, budget)
	require.NoError(t, err)
	defer transfer.Close()
	frame, _, err := transfer.Step(packet, time.Now())
	require.ErrorIs(t, err, ErrInvalidRaftMessage)
	require.Nil(t, frame, "不返回安装成功确认")
	require.Zero(t, node.hard.Commit)
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
	packet.ID.Request++
	packet.ID.Digest[0]++
	_, _, err = transfer.Step(packet, time.Now())
	require.ErrorIs(t, err, ErrInvalidSnapshotPacket)
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}

func TestRaftSnapshotConfiguration_ConflictTermAndLargeSuffix(t *testing.T) {
	source := configurationCheckpointFixture(t, filepath.Join(t.TempDir(), "source.wal"))
	defer source.Close()
	entries := raftEntries(source)
	storage, path := createRaftStorage(t)
	defer func() { storage.Close() }()
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Vote: 2, Commit: 2}, Entries: entries[:4]}))
	// 相同配置联合阶段，但快照末尾任期冲突，必须丢弃原完成后缀。
	snapshot := configurationSnapshot(t, source, 3, 2)
	require.NoError(t, storage.InstallSnapshot(snapshot))
	require.Empty(t, storage.state.entries)
	require.EqualValues(t, 2, storage.state.configuration.jointIndex)
	require.Zero(t, storage.state.configuration.finalIndex)
	_, first, _ := raftConfigurationSequence(t)
	require.NoError(t, storage.Save(RaftUpdate{HardState: storage.state.hard, Entries: []RaftEntry{{Index: 4, Term: 2, Type: RaftEntryConfigurationFinal, Data: first}}}))
	// 保留后缀大于单条 WAL 批次时仍能安装，配置预检不能误加单批次限制。
	for _, index := range []uint64{5, 6} {
		require.NoError(t, storage.Save(RaftUpdate{HardState: storage.state.hard, Entries: []RaftEntry{{Index: index, Term: 2, Data: make([]byte, maxRaftEntryBytes)}}}))
	}
	snapshot = configurationSnapshot(t, source, 4, 2)
	require.NoError(t, storage.InstallSnapshot(snapshot))
	require.Len(t, storage.state.entries, 2)
	require.EqualValues(t, 2, storage.state.configuration.stable.Version)
	require.NoError(t, storage.Close())
	var err error
	storage, err = OpenRaftStorage(path, raftTestConfig())
	require.NoError(t, err)
	require.Len(t, storage.state.entries, 2)
	require.EqualValues(t, 2, storage.state.configuration.stable.Version)
}

func FuzzRaftSnapshotConfiguration_Split(f *testing.F) {
	initial, first, _ := raftConfigurationSequence(f)
	pending, err := decodeRaftConfigurationChange(first)
	require.NoError(f, err)
	snapshot := remoteSnapshot(2, 1)
	snapshot.Data = append(raftSnapshotPrefix(2, 1, encodeRaftCheckpointConfiguration(&raftConfigurationProgress{stable: initial, pending: pending, jointIndex: 2})), snapshot.Data...)
	f.Add(snapshot.Data)
	f.Add(remoteSnapshot(2, 1).Data)
	f.Add([]byte(raftSnapshotMagic))
	f.Fuzz(func(t *testing.T, data []byte) {
		snapshot := RaftSnapshot{Index: 2, Term: 1, Data: data}
		body, configuration, err := splitRaftSnapshot(snapshot)
		if err != nil {
			return
		}
		require.LessOrEqual(t, len(body), maxSnapshotBytes)
		require.LessOrEqual(t, len(configuration), maxRaftCheckpointConfigurationBytes)
		if isRaftConfigurationSnapshot(data) {
			require.Equal(t, data, append(raftSnapshotPrefix(2, 1, configuration), body...))
		}
		_, err = snapshotTransferDigest(snapshot)
		require.NoError(t, err)
	})
}
