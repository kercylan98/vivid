package clusterstore

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRaftConfigurationRetirement_LostFinalNotification(t *testing.T) {
	for _, stage := range []string{"local-final", "replicated-final", "committed-final"} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", stage, restart), func(t *testing.T) {
				network := newRaftConfigurationNetwork(t, []uint64{1}, []uint64{2, 3})
				network.campaign(t, 1)
				network.drain(t)
				old := network.nodes[1]
				joint, out, err := old.proposeConfiguration([]uint64{2, 3}, nil)
				require.NoError(t, err)
				network.queue = out
				network.drain(t)
				final, out, err := old.completeConfiguration()
				require.NoError(t, err)
				require.Equal(t, RaftLeader, old.role, "最终记录提交前保留复制职责")
				require.Equal(t, joint, old.hard.Commit)
				if stage == "replicated-final" {
					for _, message := range out {
						_, err = network.nodes[message.To].Step(message)
						require.NoError(t, err) // 所有复制确认丢失。
					}
				} else if stage == "committed-final" {
					network.queue = out
					network.drain(t)
					require.Equal(t, final, old.hard.Commit)
					require.Equal(t, RaftFollower, old.role)
					require.Empty(t, old.peers)
				}
				for _, id := range []uint64{2, 3} {
					require.Equal(t, joint, network.nodes[id].hard.Commit, "新组未收到最终提交通知")
				}
				if restart {
					// 使用真实 WAL 重开，验证配置和选票恢复，不借助旧核心内存。
					for id, memory := range network.disks {
						path := filepath.Join(t.TempDir(), "node.wal")
						storage, err := CreateRaftStorage(path, memory.config)
						require.NoError(t, err)
						require.NoError(t, storage.Save(RaftUpdate{HardState: memory.state.hard, Entries: memory.state.entries}))
						require.NoError(t, storage.Close())
						storage, err = OpenRaftStorage(path, memory.config)
						require.NoError(t, err)
						restored, err := NewRaftNode(storage)
						require.NoError(t, err)
						require.Equal(t, network.nodes[id].configuration, restored.configuration)
						require.Equal(t, network.nodes[id].hard, restored.hard)
						memory.state = storage.state
						for i := range memory.state.entries {
							if len(memory.state.entries[i].Data) == 0 {
								memory.state.entries[i].Data = nil // 与模型的空操作表示保持一致。
							}
						}
						require.NoError(t, storage.Close())
						network.nodes[id], err = newRaftNode(memory)
						require.NoError(t, err)
					}
				}
				if stage == "local-final" {
					// 只有旧节点持有 final 时，先恢复它；自身票不能替代新组多数派。
					old = network.nodes[1]
					old.follow(0)
					network.blocked[3] = true
					network.campaign(t, 1)
					drainConfigurationNetwork(t, network)
					require.Equal(t, RaftCandidate, old.role)
					delete(network.blocked, 3)
					network.campaign(t, 1)
					drainConfigurationNetwork(t, network)
					require.Equal(t, RaftFollower, old.role, "恢复 final 提交后立即退位")
				}
				network.blocked[1] = true // 旧 Leader 永久退出，恢复不能依赖再次发送通知。
				network.campaign(t, 2)
				drainConfigurationNetwork(t, network)
				leader := network.nodes[2]
				require.Equal(t, RaftLeader, leader.role)
				index, out, err := leader.Propose([]byte("after-retirement"))
				require.NoError(t, err)
				network.queue = out
				drainConfigurationNetwork(t, network)
				for _, id := range []uint64{2, 3} {
					require.Equal(t, index, network.nodes[id].hard.Commit)
					require.EqualValues(t, 2, network.nodes[id].configurationVersion())
				}
				if stage != "replicated-final" {
					_, err = network.nodes[1].Campaign()
					require.ErrorIs(t, err, ErrRaftNotVoter)
				}
				hard := leader.hard
				_, err = leader.Step(RaftMessage{Cluster: leader.cluster, Type: RaftVoteRequest, From: 1, To: 2, Term: hard.Term + 100, Index: index, LogTerm: hard.Term})
				require.ErrorIs(t, err, ErrInvalidRaftMessage, "新组提交退役后拒绝旧编号，即使它尚不知道自己已退役")
				require.Equal(t, hard, leader.hard)
			})
		}
	}
}
