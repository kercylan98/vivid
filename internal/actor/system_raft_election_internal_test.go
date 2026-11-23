package actor

import (
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestSystem_RaftElectionDiagnosticsAndStop(t *testing.T) {
	for _, campaign := range []bool{true, false} {
		t.Run(map[bool]string{true: "campaign", false: "leader"}[campaign], func(t *testing.T) {
			gate := newOperationMetricsGate(t)
			address, peerAddress := admissionSystemAddress(t), admissionSystemAddress(t)
			system := NewSystem(vivid.WithActorSystemRemoting(address), vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(gate))
			require.NoError(t, system.Start())
			t.Cleanup(func() {
				err := system.Stop(3 * time.Second)
				require.True(t, err == nil || errors.Is(err, vivid.ErrorActorSystemAlreadyStopped), "%v", err)
			})
			peerSystem := NewSystem(vivid.WithActorSystemRemoting(peerAddress))
			require.NoError(t, peerSystem.Start())
			t.Cleanup(func() { require.NoError(t, peerSystem.Stop(3*time.Second)) })
			t.Cleanup(func() {
				select {
				case <-gate.resume:
				default:
					close(gate.resume)
				}
			})
			ref, err := NewRef(address, "/raft")
			require.NoError(t, err)
			other, err := NewRef(admissionSystemAddress(t), "/raft")
			require.NoError(t, err)
			var requests, appends atomic.Int32
			peer, err := peerSystem.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				wire, ok := ctx.Message().(*clusterstore.RaftWire)
				if !ok {
					return
				}
				m, err := clusterstore.DecodeRaftPacket(wire.Data)
				if err != nil {
					return
				}
				if m.From == 2 {
					ctx.Tell(ref, wire)
					return
				}
				if m.Type == clusterstore.RaftAppendRequest {
					appends.Add(1)
				}
				if m.Type != clusterstore.RaftVoteRequest {
					return
				}
				requests.Add(1)
				gate.armed.Store(true) // 自投票请求已通过真实 TCP，下一次保存为当选空操作。
				m.Type, m.From, m.To, m.Index, m.LogTerm = clusterstore.RaftVoteResponse, 2, 1, 0, 0
				data, err := clusterstore.EncodeRaftPacket(m)
				if err == nil {
					ctx.Tell(ref, &clusterstore.RaftWire{Data: data})
				}
			}), vivid.WithActorName("raft"))
			require.NoError(t, err)
			config := clusterstore.RaftConfig{GroupID: "election", NodeID: 1, Voters: []uint64{1, 2, 3}}
			path := filepath.Join(t.TempDir(), "node.wal")
			driver, err := clusterstore.NewRaftActor(clusterstore.RaftActorOptions{
				Path: path, Config: config, Create: true, Routes: map[uint64]vivid.ActorRef{1: ref, 2: peer, 3: other},
				HeartbeatInterval: 40 * time.Millisecond, ElectionMin: 200 * time.Millisecond, ElectionMax: 400 * time.Millisecond,
			})
			require.NoError(t, err)
			gate.armed.Store(campaign)
			_, err = system.ActorOf(driver, vivid.WithActorName("raft"))
			require.NoError(t, err)
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("竞选未进入持久化等待")
			}
			status, err := system.Ask(ref, clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
			require.NoError(t, err)
			current := status.(clusterstore.RaftRuntimeStatus)
			require.NoError(t, current.Err)
			require.True(t, current.Busy)
			require.Zero(t, current.Commit)
			if campaign {
				require.Zero(t, current.Term)
				require.Equal(t, clusterstore.RaftFollower, current.Role)
				require.Zero(t, requests.Load(), "自投票保存前不得发出 VoteRequest")
			} else {
				require.EqualValues(t, 1, current.Term)
				require.Equal(t, clusterstore.RaftCandidate, current.Role)
				require.EqualValues(t, 1, requests.Load())
			}
			require.Zero(t, appends.Load(), "空操作保存前不得广播 Leader 日志")
			local, err := system.Ask(ref, clusterstore.RaftRuntimeLocalGet{Key: "pending"}, time.Second).Result()
			require.NoError(t, err)
			require.NoError(t, local.(clusterstore.RaftRuntimeRecord).Err)
			group, err := clusterstore.RaftControlGroup(config)
			require.NoError(t, err)
			data, err := clusterstore.EncodeRaftPacket(clusterstore.RaftMessage{Cluster: group, Type: clusterstore.RaftVoteResponse, From: 2, To: 1, Term: 4})
			require.NoError(t, err)
			peerSystem.Tell(peer, &clusterstore.RaftWire{Data: data})
			require.Eventually(t, func() bool {
				status, err := system.Ask(ref, clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
				return err == nil && status.(clusterstore.RaftRuntimeStatus).Role == clusterstore.RaftFollower && status.(clusterstore.RaftRuntimeStatus).QueuedOperations > 0
			}, 2*time.Second, 5*time.Millisecond, "有效高任期响应须在刷盘等待期间撤销竞选")
			require.ErrorIs(t, system.Stop(40*time.Millisecond), vivid.ErrorActorSystemStopFailed)
			_, err = clusterstore.OpenRaftStorage(path, config)
			require.ErrorIs(t, err, clusterstore.ErrJournalInUse)
			close(gate.resume)
			require.NoError(t, system.Stop(3*time.Second))
			require.Zero(t, appends.Load())
			recovered, err := clusterstore.OpenRaftStorage(path, config)
			require.NoError(t, err)
			hard, err := recovered.State()
			require.NoError(t, err)
			require.Equal(t, clusterstore.RaftHardState{Term: 1, Vote: 1}, hard)
			last, err := recovered.LastIndex()
			require.NoError(t, err)
			if campaign {
				require.Zero(t, last)
			} else {
				require.EqualValues(t, 1, last)
			}
			require.NoError(t, recovered.Close())
		})
	}
}
