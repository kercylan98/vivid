package clusterstore

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRaftConfigurationChange_Codec(t *testing.T) {
	current := RaftConfig{GroupID: "changes", NodeID: 1, Version: 7, Voters: []uint64{3, 1, 2}, Learners: []uint64{5, 4}}
	voters, learners := []uint64{2, 1, 3}, []uint64{6, 4, 5}
	data, err := encodeRaftConfigurationChange(current, voters, learners)
	require.NoError(t, err)
	require.Equal(t, []uint64{3, 1, 2}, current.Voters)
	require.Equal(t, []uint64{5, 4}, current.Learners)
	require.Equal(t, []uint64{2, 1, 3}, voters)
	require.Equal(t, []uint64{6, 4, 5}, learners)
	change, err := decodeRaftConfigurationChange(data)
	require.NoError(t, err)
	require.EqualValues(t, 8, change.Version)
	require.Equal(t, []uint64{1, 2, 3}, change.Voters)
	require.Equal(t, []uint64{4, 5, 6}, change.Learners)
	require.NoError(t, change.check(current))
	// 记录不绑定提出它的本地节点，其他旧配置成员可校验相同内容。
	current.NodeID, current.Voters = 4, []uint64{1, 3, 2}
	require.NoError(t, change.check(current))
	again, err := encodeRaftConfigurationChange(current, []uint64{1, 3, 2}, []uint64{5, 6, 4})
	require.NoError(t, err)
	require.Equal(t, data, again)
	voters[0], learners[0] = 99, 99
	require.Equal(t, data, again, "编码结果不借用调用方成员列表")
	clear(data)
	require.NoError(t, change.check(current), "解码结果不借用输入缓冲")
	change.Voters = append(change.Voters, 99)
	require.Equal(t, []uint64{4, 5, 6}, change.Learners, "成员切片共用分配时仍须隔离 append 容量")
	change.Learners[0] = 88
	independent, err := decodeRaftConfigurationChange(again)
	require.NoError(t, err)
	require.Equal(t, []uint64{4, 5, 6}, independent.Learners)
}

func TestRaftConfigurationChange_Targets(t *testing.T) {
	current := RaftConfig{GroupID: "changes", NodeID: 1, Voters: []uint64{1, 2, 3}, Learners: []uint64{4}}
	for _, tc := range []struct {
		name     string
		voters   []uint64
		learners []uint64
	}{
		{"add learner", []uint64{1, 2, 3}, []uint64{4, 5}},
		{"remove learner", []uint64{1, 2, 3}, nil},
		{"promote learner", []uint64{1, 2, 3, 4}, nil},
		{"remove proposer", []uint64{2, 3}, []uint64{4}},
		{"demote proposer", []uint64{2, 3}, []uint64{1, 4}},
		{"replace voters", []uint64{5, 6, 7}, []uint64{4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := encodeRaftConfigurationChange(current, tc.voters, tc.learners)
			require.NoError(t, err)
			change, err := decodeRaftConfigurationChange(data)
			require.NoError(t, err)
			require.NoError(t, change.check(current), "目标合法不代表已具备晋升或变更多数派资格")
		})
	}
	maximum := make([]uint64, maxRaftMembers-1)
	for i := range maximum {
		maximum[i] = uint64(i + 2)
	}
	data, err := encodeRaftConfigurationChange(current, []uint64{1}, maximum)
	require.NoError(t, err)
	require.Len(t, data, raftConfigurationChangeBytes+maxRaftMembers*8)
	change, err := decodeRaftConfigurationChange(data)
	require.NoError(t, err)
	require.NoError(t, change.check(current))
}

func TestRaftConfigurationChange_Preconditions(t *testing.T) {
	current := RaftConfig{GroupID: "changes", NodeID: 1, Version: 7, Voters: []uint64{1, 2, 3}, Learners: []uint64{4}}
	data, err := encodeRaftConfigurationChange(current, []uint64{1, 2, 3}, []uint64{4, 5})
	require.NoError(t, err)
	change, err := decodeRaftConfigurationChange(data)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		mutate func(*RaftConfig)
		want   error
	}{
		{"different group", func(c *RaftConfig) { c.GroupID = "another" }, ErrRaftIdentity},
		{"stale version", func(c *RaftConfig) { c.Version-- }, ErrRaftConfigurationConflict},
		{"newer version", func(c *RaftConfig) { c.Version++ }, ErrRaftConfigurationConflict},
		{"different voters", func(c *RaftConfig) { c.Voters = []uint64{1, 2, 5} }, ErrRaftConfigurationConflict},
		{"different learners", func(c *RaftConfig) { c.Learners = []uint64{5} }, ErrRaftConfigurationConflict},
		{"different roles", func(c *RaftConfig) { c.Voters, c.Learners = []uint64{1, 2, 4}, []uint64{3} }, ErrRaftConfigurationConflict},
		{"version exhausted", func(c *RaftConfig) { c.Version = ^uint64(0) }, ErrRaftExhausted},
		{"invalid current node", func(c *RaftConfig) { c.NodeID = 8 }, ErrInvalidRaftConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := current
			tc.mutate(&other)
			require.ErrorIs(t, change.check(other), tc.want)
		})
	}
	change.Version += 2
	require.ErrorIs(t, change.check(current), ErrRaftConfigurationConflict)
	change.Version -= 2
	change.Learners = []uint64{4}
	require.ErrorIs(t, change.check(current), ErrInvalidRaftConfigurationChange, "拒绝没有成员变化的记录")
}

func TestRaftConfigurationChange_Invalid(t *testing.T) {
	current := RaftConfig{GroupID: "changes", NodeID: 1, Voters: []uint64{1, 2, 3}}
	for _, target := range []struct{ voters, learners []uint64 }{
		{nil, []uint64{1}}, {[]uint64{0}, nil}, {[]uint64{1, 1}, nil},
		{[]uint64{1}, []uint64{0}}, {[]uint64{1}, []uint64{2, 2}}, {[]uint64{1}, []uint64{1}},
		{[]uint64{1, 2, 3}, nil}, {make([]uint64, maxRaftMembers+1), nil},
		{[]uint64{1}, make([]uint64, maxRaftMembers)},
	} {
		data, err := encodeRaftConfigurationChange(current, target.voters, target.learners)
		require.ErrorIs(t, err, ErrInvalidRaftConfigurationChange)
		require.Nil(t, data)
	}
	exhausted := current
	exhausted.Version = ^uint64(0)
	_, err := encodeRaftConfigurationChange(exhausted, []uint64{1}, nil)
	require.ErrorIs(t, err, ErrRaftExhausted)
	current.Version = ^uint64(0) - 1
	data, err := encodeRaftConfigurationChange(current, []uint64{1, 2}, []uint64{3, 4})
	require.NoError(t, err)
	change, err := decodeRaftConfigurationChange(data)
	require.NoError(t, err)
	require.NoError(t, change.check(current), "最大版本可以到达但不能回绕")
	for size := range len(data) {
		_, err := decodeRaftConfigurationChange(data[:size])
		require.ErrorIs(t, err, ErrInvalidRaftConfigurationChange)
	}
	for _, mutate := range []func([]byte) []byte{
		func(b []byte) []byte { b[7]++; return b },
		func(b []byte) []byte { clear(b[8:40]); return b },
		func(b []byte) []byte { clear(b[40:72]); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[72:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[72:], 1); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint16(b[80:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint16(b[82:], maxRaftMembers); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[84:], 0); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[92:], 1); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[84:], 9); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[100:], 1); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint64(b[108:], 3); return b },
		func(b []byte) []byte { return append(b, 0) },
	} {
		_, err := decodeRaftConfigurationChange(mutate(bytes.Clone(data)))
		require.ErrorIs(t, err, ErrInvalidRaftConfigurationChange)
	}
	_, err = decodeRaftConfigurationChange(make([]byte, raftConfigurationChangeBytes+maxRaftMembers*8+1))
	require.ErrorIs(t, err, ErrInvalidRaftConfigurationChange)
}

func TestRaftConfigurationChange_DoesNotActivate(t *testing.T) {
	config := RaftConfig{GroupID: "changes", NodeID: 1, Voters: []uint64{1}}
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { storage.Close() })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	data, err := encodeRaftConfigurationChange(config, []uint64{1}, []uint64{2})
	require.NoError(t, err)
	_, err = DecodeCommand(data)
	require.ErrorIs(t, err, ErrInvalidCommand, "配置记录不可作为普通业务命令解码")
	command, err := EncodeCommand(Command{Operation: Put, Key: "value", Value: data})
	require.NoError(t, err)
	_, err = decodeRaftConfigurationChange(command)
	require.ErrorIs(t, err, ErrInvalidRaftConfigurationChange)
	_, _, err = node.Propose(data) // 普通提案保存不透明负载，不能凭负载内容切换条目类型。
	require.NoError(t, err)
	status, err := node.Status()
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Commit)
	require.EqualValues(t, 1, status.ConfigurationVersion, "本地提交不自动激活记录中的目标")
	store, err := replayRaftStore(node, &Store{}, nil)
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.EqualValues(t, 1, store.Index(), "普通条目中的配置负载不能被吞作空操作")
	require.NoError(t, storage.Close())
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	require.Empty(t, storage.Configuration().Learners)
	entry, err := storage.Entry(2)
	require.NoError(t, err)
	change, err := decodeRaftConfigurationChange(entry.Data)
	require.NoError(t, err)
	require.NoError(t, change.check(storage.Configuration()))
	require.NoError(t, storage.Close())
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	storage, err = OpenRaftStorage(path, config)
	require.NoError(t, err)
	require.NoError(t, change.check(storage.Configuration()))
	require.NoError(t, storage.Close())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after, "前置校验不自行写入配置或 WAL")
	decoded, err := DecodeCommand(command)
	require.NoError(t, err)
	require.Equal(t, data, decoded.Value, "业务值可以保存相同字节，不改变其业务语义")
}

func FuzzRaftConfigurationChange_Decode(f *testing.F) {
	current := RaftConfig{GroupID: "fuzz-changes", NodeID: 1, Voters: []uint64{1}}
	valid, _ := encodeRaftConfigurationChange(current, []uint64{1}, []uint64{2})
	f.Add(valid)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		change, err := decodeRaftConfigurationChange(data)
		if err != nil {
			return
		}
		require.True(t, change.valid())
		require.Len(t, data, raftConfigurationChangeBytes+(len(change.Voters)+len(change.Learners))*8)
		require.True(t, slices.IsSorted(change.Voters))
		require.True(t, slices.IsSorted(change.Learners))
		if change.check(current) == nil {
			encoded, err := encodeRaftConfigurationChange(current, change.Voters, change.Learners)
			require.NoError(t, err)
			require.Equal(t, data, encoded)
		}
	})
}

func BenchmarkRaftConfigurationChange(b *testing.B) {
	for _, count := range []int{3, maxRaftMembers} {
		name := "three-members"
		if count == maxRaftMembers {
			name = "maximum-members"
		}
		b.Run(name, func(b *testing.B) {
			current := RaftConfig{GroupID: "configuration-bench", NodeID: 1, Voters: []uint64{1}}
			learners := make([]uint64, count-1)
			for i := range learners {
				learners[i] = uint64(i + 2)
			}
			b.ReportAllocs()
			for b.Loop() {
				data, err := encodeRaftConfigurationChange(current, []uint64{1}, learners)
				if err != nil {
					b.Fatal(err)
				}
				change, err := decodeRaftConfigurationChange(data)
				if err != nil {
					b.Fatal(err)
				}
				if err := change.check(current); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
