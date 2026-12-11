package actor

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestSystem_RaftOperationsResponseTermDiagnostics(t *testing.T) {
	for _, kind := range []clusterstore.RaftMessageType{clusterstore.RaftVoteResponse, clusterstore.RaftAppendResponse, clusterstore.RaftReadResponse} {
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
		peer, err := peerSystem.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
			if wire, ok := ctx.Message().(*clusterstore.RaftWire); ok {
				ctx.Tell(ref, wire)
			}
		}), vivid.WithActorName("raft"))
		require.NoError(t, err)
		config := clusterstore.RaftConfig{GroupID: "response-term", NodeID: 1, Voters: []uint64{1, 2, 3}}
		path := filepath.Join(t.TempDir(), "node.wal")
		driver, err := clusterstore.NewRaftActor(clusterstore.RaftActorOptions{
			Path: path, Config: config, Create: true, Routes: map[uint64]vivid.ActorRef{1: ref, 2: peer, 3: other},
			HeartbeatInterval: time.Minute, ElectionMin: time.Hour, ElectionMax: 2 * time.Hour,
		})
		require.NoError(t, err)
		_, err = system.ActorOf(driver, vivid.WithActorName("raft"))
		require.NoError(t, err)
		status, err := system.Ask(ref, clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
		require.NoError(t, err)
		require.NoError(t, status.(clusterstore.RaftRuntimeStatus).Err)
		group, err := clusterstore.RaftControlGroup(config)
		require.NoError(t, err)
		message := clusterstore.RaftMessage{Cluster: group, Type: kind, From: 2, To: 1, Term: 4}
		if kind != clusterstore.RaftVoteResponse {
			message.Request = 1
		}
		if kind == clusterstore.RaftReadResponse {
			message.Index = 1
		}
		data, err := clusterstore.EncodeRaftPacket(message)
		require.NoError(t, err)
		gate.armed.Store(true)
		peerSystem.Tell(peer, &clusterstore.RaftWire{Data: data})
		select {
		case <-gate.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("真实 TCP 响应未进入任期持久化")
		}
		status, err = system.Ask(ref, clusterstore.RaftRuntimeStatusRequest{}, time.Second).Result()
		require.NoError(t, err)
		current := status.(clusterstore.RaftRuntimeStatus)
		require.NoError(t, current.Err)
		require.True(t, current.Busy)
		require.Zero(t, current.Term, "诊断不能提前发布未持久化的新任期")
		require.Equal(t, clusterstore.RaftFollower, current.Role)
		local, err := system.Ask(ref, clusterstore.RaftRuntimeLocalGet{Key: "pending"}, time.Second).Result()
		require.NoError(t, err)
		require.NoError(t, local.(clusterstore.RaftRuntimeRecord).Err)
		require.ErrorIs(t, system.Stop(40*time.Millisecond), vivid.ErrorActorSystemStopFailed)
		_, err = clusterstore.OpenRaftStorage(path, config)
		require.ErrorIs(t, err, clusterstore.ErrJournalInUse)
		close(gate.resume)
		require.NoError(t, system.Stop(3*time.Second))
		recovered, err := clusterstore.OpenRaftStorage(path, config)
		require.NoError(t, err)
		hard, err := recovered.State()
		require.NoError(t, err)
		require.EqualValues(t, 4, hard.Term)
		require.Zero(t, hard.Vote)
		require.NoError(t, recovered.Close())
	}
}
