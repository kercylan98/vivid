package clusterstore

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// campaignStorageNode 使用真实节点存储与内存副本完成初始选举、复制和提交通知。
func campaignStorageNode(t testing.TB, node *RaftNode) {
	t.Helper()
	nodes := map[uint64]*RaftNode{node.config.NodeID: node}
	for _, id := range node.config.Voters {
		if id == node.config.NodeID {
			continue
		}
		config := node.config
		config.NodeID = id
		peer, err := newRaftNode(&memoryRaftStorage{config: config})
		require.NoError(t, err)
		nodes[id] = peer
	}
	queue, err := node.Campaign()
	require.NoError(t, err)
	for count := 0; len(queue) != 0; count++ {
		require.Less(t, count, 10000)
		message := queue[0]
		queue = queue[1:]
		out, err := nodes[message.To].Step(message)
		require.NoError(t, err)
		queue = append(queue, out...)
	}
	require.Equal(t, RaftLeader, node.role)
	require.EqualValues(t, 1, node.hard.Commit)
}

// acknowledgeStorageProposal 只确认本次在途批次，不用伪造更大的 Match 越过复制边界。
func acknowledgeStorageProposal(node *RaftNode) error {
	peer := node.peers[2]
	_, err := node.Step(RaftMessage{Cluster: node.cluster, Type: RaftAppendResponse,
		From: 2, To: node.config.NodeID, Term: node.hard.Term, Request: peer.request,
		Index: peer.previous, Match: peer.sent})
	return err
}

func TestRaftNode_AtomicLocalEntry(t *testing.T) {
	for _, voters := range [][]uint64{{1}, {1, 2, 3}} {
		t.Run(fmt.Sprint(len(voters)), func(t *testing.T) {
			config := RaftConfig{GroupID: "atomic", NodeID: 1, Voters: voters}
			path := filepath.Join(t.TempDir(), "node.wal")
			storage, err := CreateRaftStorage(path, config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, storage.Close()) })
			gate := &storageSyncGate{journalFile: storage.journal.file}
			storage.journal.file = gate
			node, err := NewRaftNode(storage)
			require.NoError(t, err)
			campaignStorageNode(t, node)
			if len(voters) == 1 {
				require.EqualValues(t, 2, gate.count.Load(), "任期自投票与空操作各刷盘一次，空操作追加与提交不拆批")
			}
			gate.count.Store(0)
			sequence := storage.journal.Sequence()
			index, out, err := node.Propose([]byte("owner"))
			require.NoError(t, err)
			require.EqualValues(t, 2, index)
			require.EqualValues(t, 1, gate.count.Load())
			require.Equal(t, sequence+1, storage.journal.Sequence())
			wantCommit := uint64(1)
			if len(voters) == 1 {
				wantCommit = index
				require.Empty(t, out)
			} else {
				require.Len(t, out, 2)
			}
			require.Equal(t, wantCommit, node.hard.Commit, "只有固定单投票组能在本地保存时提交")
			require.NoError(t, storage.Close())
			recovered, err := OpenRaftStorage(path, config)
			require.NoError(t, err)
			defer recovered.Close()
			hard, err := recovered.State()
			require.NoError(t, err)
			require.Equal(t, wantCommit, hard.Commit)
			entry, err := recovered.Entry(index)
			require.NoError(t, err)
			require.Equal(t, []byte("owner"), entry.Data)
			restored, err := NewRaftNode(recovered)
			require.NoError(t, err)
			require.Equal(t, RaftFollower, restored.role, "持久化提交不恢复 Leader 身份")
		})
	}
}

func TestRaftNode_AtomicLocalEntryTruncatedTail(t *testing.T) {
	config := RaftConfig{GroupID: "atomic-tail", NodeID: 1, Voters: []uint64{1}}
	directory := t.TempDir()
	path := filepath.Join(directory, "source.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	node, err := NewRaftNode(storage)
	require.NoError(t, err)
	campaignStorageNode(t, node)
	start := storage.journal.offset
	_, _, err = node.Propose([]byte("owner"))
	require.NoError(t, err)
	require.NoError(t, storage.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	for end := start; end <= int64(len(data)); end++ {
		t.Run(fmt.Sprint(end-start), func(t *testing.T) {
			partial := filepath.Join(directory, fmt.Sprint(end)+".wal")
			require.NoError(t, os.WriteFile(partial, data[:end], 0600))
			recovered, err := OpenRaftStorage(partial, config)
			require.NoError(t, err)
			defer recovered.Close()
			hard, err := recovered.State()
			require.NoError(t, err)
			last, err := recovered.LastIndex()
			require.NoError(t, err)
			want := uint64(1)
			if end == int64(len(data)) {
				want = 2
			}
			require.Equal(t, want, last)
			require.Equal(t, want, hard.Commit, "不完整批次不能只恢复条目或提交位置")
		})
	}
}

func TestRaftNode_AtomicElectionCommitsPreviousTerm(t *testing.T) {
	config := RaftConfig{GroupID: "atomic-election", NodeID: 1, Voters: []uint64{1}}
	path := filepath.Join(t.TempDir(), "node.wal")
	storage, err := CreateRaftStorage(path, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 2, Vote: 1}, Entries: []RaftEntry{
		{Index: 1, Term: 1, Data: []byte("first")},
		{Index: 2, Term: 2, Data: []byte("second")},
	}}))
	require.NoError(t, storage.Close())
	recovered, err := OpenRaftStorage(path, config)
	require.NoError(t, err)
	defer recovered.Close()
	gate := &storageSyncGate{journalFile: recovered.journal.file}
	recovered.journal.file = gate
	node, err := NewRaftNode(recovered)
	require.NoError(t, err)
	_, err = node.Campaign()
	require.NoError(t, err)
	require.EqualValues(t, 2, gate.count.Load())
	require.Equal(t, RaftHardState{Term: 3, Vote: 1, Commit: 3}, node.hard)
	entries, err := node.Committed(0)
	require.NoError(t, err)
	require.Equal(t, []RaftEntry{
		{Index: 1, Term: 1, Data: []byte("first")},
		{Index: 2, Term: 2, Data: []byte("second")},
		{Index: 3, Term: 3},
	}, entries, "旧任期日志须经本任期空操作建立提交边界")
}
