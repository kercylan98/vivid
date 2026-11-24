package clusterstore

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRaftConfiguration_Identity(t *testing.T) {
	base, err := normalizeRaftConfig(raftTestConfig())
	require.NoError(t, err)
	require.EqualValues(t, 1, base.Version)
	for _, test := range []struct {
		name   string
		config RaftConfig
		group  bool
		token  bool
	}{
		{"reordered", RaftConfig{GroupID: "orders", NodeID: 2, Version: 1, Voters: []uint64{2, 3, 1}}, true, true},
		{"version", RaftConfig{GroupID: "orders", NodeID: 1, Version: 2, Voters: []uint64{1, 2, 3}}, true, false},
		{"voters", RaftConfig{GroupID: "orders", NodeID: 1, Version: 1, Voters: []uint64{1, 2, 4}}, true, false},
		{"group", RaftConfig{GroupID: "another", NodeID: 1, Version: 1, Voters: []uint64{1, 2, 3}}, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, err := normalizeRaftConfig(test.config)
			require.NoError(t, err)
			require.Equal(t, test.group, raftGroupIdentity(base) == raftGroupIdentity(config))
			node, err := newRaftNode(&memoryRaftStorage{config: config})
			require.NoError(t, err)
			group, err := RaftControlGroup(test.config)
			require.NoError(t, err)
			require.Equal(t, node.cluster, group, "共识与控制入口须使用相同边界")
			require.Equal(t, test.token, raftGroupToken(base) == group)
		})
	}
}

func TestRaftConfiguration_Recovery(t *testing.T) {
	config := raftTestConfig()
	config.Version = 7
	path := filepath.Join(t.TempDir(), "configuration.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Vote: 1, Commit: 1}, Entries: []RaftEntry{{Index: 1, Term: 1}}}))
	for _, stage := range []string{"created", "compacted", "installed"} {
		t.Run(stage, func(t *testing.T) {
			switch stage {
			case "compacted":
				require.NoError(t, storage.Compact(remoteSnapshot(1, 1).Data))
			case "installed":
				require.NoError(t, storage.InstallSnapshot(remoteSnapshot(2, 2)))
			}
			require.EqualValues(t, 7, storage.Configuration().Version)
			require.NoError(t, storage.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			wrong := config
			wrong.Version++
			rejected, err := OpenRaftStorage(path, wrong)
			require.ErrorIs(t, err, ErrRaftIdentity)
			require.Nil(t, rejected)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after, "配置不匹配不能重建或覆盖已有 WAL")
			storage, err = OpenRaftStorage(path, config)
			require.NoError(t, err)
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			status, err := node.Status()
			require.NoError(t, err)
			require.EqualValues(t, 7, status.ConfigurationVersion)
		})
	}
}

func TestRaftConfiguration_InvalidRecord(t *testing.T) {
	config, err := normalizeRaftConfig(raftTestConfig())
	require.NoError(t, err)
	valid := encodeRaftConfig(config)
	zero := bytes.Clone(valid)
	binary.LittleEndian.PutUint64(zero[19:], 0)
	// 旧记录没有配置版本，不能按新布局恢复或自动初始化。
	legacy := append(bytes.Clone(valid[:19]), valid[27:29]...)
	legacy = append(legacy, valid[31:]...)
	legacy[8] = 1
	for _, record := range [][]byte{zero, legacy} {
		require.False(t, validRaftConfigRecord(record))
		journal, path := createJournal(t)
		_, err := journal.Append(record)
		require.NoError(t, err)
		require.NoError(t, journal.Close())
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		storage, err := OpenRaftStorage(path, config)
		require.ErrorIs(t, err, ErrInvalidRaftState)
		require.Nil(t, storage)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, before, after)
		check, err := OpenJournal(path, nil)
		require.NoError(t, err, "恢复失败必须释放文件锁")
		require.NoError(t, check.Close())
	}
}

func TestRaftConfiguration_RejectsMessages(t *testing.T) {
	network := newRaftNetwork(t, 3)
	network.campaign(t, 1)
	network.drain(t)
	node := network.nodes[1]
	before, err := node.Status()
	require.NoError(t, err)
	hard, saves, hint := node.hard, network.disks[1].saves, node.termHint
	for _, config := range []RaftConfig{
		{GroupID: "test", NodeID: 2, Version: 2, Voters: []uint64{1, 2, 3}},
		{GroupID: "test", NodeID: 2, Version: 1, Voters: []uint64{1, 2, 4}},
	} {
		foreign, err := newRaftNode(&memoryRaftStorage{config: config})
		require.NoError(t, err)
		for _, kind := range []RaftMessageType{RaftVoteRequest, RaftVoteResponse, RaftAppendRequest, RaftAppendResponse, RaftSnapshotRequest, RaftSnapshotResponse, RaftReadRequest, RaftReadResponse} {
			message := foreign.message(kind, 1, 1, 0, 0)
			message.Term = node.hard.Term + 100
			switch kind {
			case RaftVoteRequest, RaftVoteResponse:
				message.Request = 0
			case RaftSnapshotRequest:
				snapshot := remoteSnapshot(1, 1)
				message.Index, message.LogTerm, message.Snapshot = 1, 1, &snapshot
			case RaftSnapshotResponse:
				message.Index, message.Match = 1, 1
			case RaftReadRequest, RaftReadResponse:
				message.Index = 1
			}
			local := message
			local.Cluster = node.cluster
			require.True(t, node.validMessage(local), "相同配置的包须通过入口校验，避免其他字段掩盖隔离错误")
			out, err := node.Step(message)
			require.ErrorIs(t, err, ErrInvalidRaftMessage)
			require.Empty(t, out)
			if kind == RaftVoteRequest || kind == RaftAppendRequest {
				incoming, err := node.prepareIncoming(message)
				require.ErrorIs(t, err, ErrInvalidRaftMessage)
				require.Nil(t, incoming)
			} else if raftResponseType(kind) {
				persistence, err := node.prepareTermResponse(message)
				require.ErrorIs(t, err, ErrInvalidRaftMessage)
				require.Nil(t, persistence)
			}
		}
	}
	after, err := node.Status()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, hard, network.disks[1].state.hard)
	require.Equal(t, saves, network.disks[1].saves)
	require.Equal(t, hint, node.termHint)
	require.Nil(t, node.pending)
}

func TestRaftConfiguration_RejectsSnapshot(t *testing.T) {
	_, sender, receiver, budget := transferFixture(t, 0, SnapshotTransferLimits{})
	now := time.Now()
	frame, err := sender.Send(3, now)
	require.NoError(t, err)
	defer frame.Release()
	packet := decodeTransferFrame(t, frame)
	before, err := receiver.node.Status()
	require.NoError(t, err)
	usage := budget.Usage()
	for _, config := range []RaftConfig{
		{GroupID: "test", NodeID: 1, Version: 2, Voters: []uint64{1, 2, 3}},
		{GroupID: "test", NodeID: 1, Version: 1, Voters: []uint64{1, 3, 4}},
	} {
		packet.ID.Cluster, err = RaftControlGroup(config)
		require.NoError(t, err)
		packet.ID.Term = before.Term + 100
		require.True(t, packet.valid())
		ack, out, err := receiver.Step(packet, now)
		require.ErrorIs(t, err, ErrInvalidSnapshotPacket)
		require.Nil(t, ack)
		require.Empty(t, out)
		require.Nil(t, receiver.incoming)
		require.Equal(t, usage, budget.Usage(), "拒绝其他配置的块不能申请接收额度")
	}
	after, err := receiver.node.Status()
	require.NoError(t, err)
	require.Equal(t, before, after)
	sender.Close()
	frame.Release()
	require.Equal(t, SnapshotTransferUsage{}, budget.Usage())
}
