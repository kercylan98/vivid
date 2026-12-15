package actor

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

// runtimeConfigurationRecord 构造网络记录夹具，独立于共识核心的配置提案入口。
// 这里固定规范成员顺序；记录仍须经过实际 WAL、协议接纳和状态机恢复校验。
func runtimeConfigurationRecord(initial clusterstore.RaftConfig, voters, learners []uint64) []byte {
	identity := binary.LittleEndian.AppendUint64(nil, 1)
	identity = binary.LittleEndian.AppendUint16(identity, uint16(len(initial.Voters)))
	identity = binary.LittleEndian.AppendUint16(identity, uint16(len(initial.Learners)))
	for _, members := range [][]uint64{initial.Voters, initial.Learners} {
		for _, id := range members {
			identity = binary.LittleEndian.AppendUint64(identity, id)
		}
	}
	group := sha256.Sum256([]byte("vivid/raft/group/v1\x00" + initial.GroupID))
	previous := sha256.Sum256(identity)
	data := append([]byte("VIVIDCF1"), group[:]...)
	data = append(data, previous[:]...)
	data = binary.LittleEndian.AppendUint64(data, 2)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(voters)))
	data = binary.LittleEndian.AppendUint16(data, uint16(len(learners)))
	for _, members := range [][]uint64{voters, learners} {
		for _, id := range members {
			data = binary.LittleEndian.AppendUint64(data, id)
		}
	}
	return data
}

func TestSystem_RaftConfigurationPromotedLeaderRecovery(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprint(compact), func(t *testing.T) {
			initial := clusterstore.RaftConfig{GroupID: "runtime-configuration", Voters: []uint64{1, 2}, Learners: []uint64{3}}
			record := runtimeConfigurationRecord(initial, []uint64{3}, []uint64{1, 2})
			n := newRaftRuntimeConfigurationTuned(t, false, func(id uint64, path string) {
				config := initial
				config.NodeID = id
				storage, err := clusterstore.CreateRaftStorage(path, config)
				require.NoError(t, err)
				defer storage.Close()
				entries := []clusterstore.RaftEntry{{Index: 1, Term: 1}}
				store := new(clusterstore.Store)
				_, err = store.Apply(1, clusterstore.Command{})
				require.NoError(t, err)
				if id == 1 {
					// 联合配置提交前已有旧组多数派保存它，不能让整个旧多数派都丢失配置。
					entries = append(entries, clusterstore.RaftEntry{Index: 2, Term: 1, Type: clusterstore.RaftEntryConfiguration, Data: record})
					_, err = store.Apply(2, clusterstore.Command{})
					require.NoError(t, err)
				}
				if id == 3 {
					entries = append(entries,
						clusterstore.RaftEntry{Index: 2, Term: 1, Type: clusterstore.RaftEntryConfiguration, Data: record},
						clusterstore.RaftEntry{Index: 3, Term: 1, Type: clusterstore.RaftEntryConfigurationFinal, Data: record})
					for index := uint64(2); index <= 3; index++ {
						_, err = store.Apply(index, clusterstore.Command{})
						require.NoError(t, err)
					}
					for i := range 5 {
						command := clusterstore.Command{Operation: clusterstore.Put, Key: fmt.Sprint(i), Value: bytes.Repeat([]byte{byte(i + 1)}, 1<<20)}
						data, err := clusterstore.EncodeCommand(command)
						require.NoError(t, err)
						index := uint64(len(entries) + 1)
						entries = append(entries, clusterstore.RaftEntry{Index: index, Term: 1, Data: data})
						_, err = store.Apply(index, command)
						require.NoError(t, err)
					}
				}
				// 按真实单批上限保存大负载；后续批次只能提交已存在的前缀。
				for _, entry := range entries {
					require.NoError(t, storage.Save(clusterstore.RaftUpdate{HardState: clusterstore.RaftHardState{Term: 1, Commit: entry.Index}, Entries: []clusterstore.RaftEntry{entry}}))
				}
				if id == 3 && compact {
					node, err := clusterstore.NewRaftNode(storage)
					require.NoError(t, err)
					require.NoError(t, node.Compact(store.Snapshot()))
				}
			}, initial, false, tuneFastRaftRuntime)
			t.Cleanup(func() {
				if t.Failed() {
					for id := uint64(1); id <= 3; id++ {
						t.Logf("node %d: %+v budget=%+v", id, n.status(t, id), n.budgets[id].Usage())
					}
				}
			})
			// 原 Learner 必须由实际周期调度自行当选，随后经 TCP 补齐旧角色副本。
			require.EqualValues(t, 3, n.leader(t, 3))
			index := n.propose(t, 3, "promoted-leader")
			n.committed(t, index, 1, 2, 3)
			for id := uint64(1); id <= 3; id++ {
				status := n.status(t, id)
				require.EqualValues(t, 2, status.ConfigurationVersion)
				require.Equal(t, id != 3, status.Learner)
				for i := range 5 {
					require.Equal(t, bytes.Repeat([]byte{byte(i + 1)}, 1<<20), n.get(t, id, fmt.Sprint(i)).Value)
				}
			}
			// 旧 voter 降级后隔离超过最长竞选等待，不得自投票或触发运行时失败。
			n.partition(1)
			term := n.status(t, 1).Term
			require.Never(t, func() bool {
				status := n.status(t, 1)
				return status.Term != term || status.Role != clusterstore.RaftFollower || !status.Learner
			}, time.Second, 20*time.Millisecond)
			n.partition()
			require.NoError(t, n.systems[3].Stop(3*time.Second))
			delete(n.systems, 3)
			n.start(t, 3, false)
			require.EqualValues(t, 3, n.leader(t, 3))
			index = n.propose(t, 3, "after-restart")
			n.committed(t, index, 1, 2, 3)
			require.Equal(t, []byte("after-restart"), n.get(t, 2, "after-restart").Value)
		})
	}
}
