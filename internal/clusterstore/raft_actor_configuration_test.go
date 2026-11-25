package clusterstore

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func startConfigurationDriver(t *testing.T, path string, config RaftConfig) (*RaftActor, *operationTestContext) {
	t.Helper()
	routes := make(map[uint64]vivid.ActorRef)
	for _, id := range raftMembers(config) {
		routes[id] = &proposalRouteRef{id: id}
	}
	ctx := &operationTestContext{system: &operationTestSystem{ActorSystem: &raftEntryTestSystem{}, box: &operationTestMailbox{replies: make(chan vivid.Envelop, 2048)}, notifications: make(chan vivid.Message, 2048)}, self: routes[config.NodeID], scheduler: new(electionTestScheduler)}
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	driver := &RaftActor{opts: RaftActorOptions{Config: config, Path: path, Routes: routes, SnapshotBudget: budget, HeartbeatInterval: time.Millisecond, ElectionMin: time.Second, ElectionMax: 2 * time.Second, MaxPendingBytes: 16 << 20, MaxPendingExecutions: 1024, MaxPendingReads: 1024}}
	t.Cleanup(func() {
		ctx.message = new(vivid.OnKill)
		driver.OnReceive(ctx)
	})
	ctx.message = new(vivid.OnLaunch)
	driver.OnReceive(ctx)
	return driver, ctx
}

func configurationDriverWire(t *testing.T, node *RaftNode, from, term, commit uint64, entries ...RaftEntry) *RaftWire {
	t.Helper()
	index := uint64(1)
	if len(entries) > 0 {
		index = entries[0].Index - 1
	}
	previousTerm, err := node.storage.Term(index)
	require.NoError(t, err)
	data, err := EncodeRaftPacket(RaftMessage{Cluster: node.cluster, Type: RaftAppendRequest, From: from, To: node.config.NodeID, Term: term, Request: term, Index: index, LogTerm: previousTerm, Commit: commit, Entries: entries})
	require.NoError(t, err)
	return &RaftWire{Data: data}
}

func TestRaftActorConfiguration_PublishAndApply(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1, 2, 3}, []uint64{4, 5})
			storage := driver.storage
			data, err := encodeRaftConfigurationChange(driver.node.config, []uint64{4, 5}, []uint64{2, 3})
			require.NoError(t, err)
			ctx.message = configurationDriverWire(t, driver.node, 2, 4, 2, RaftEntry{Index: 2, Term: 4, Type: RaftEntryConfiguration, Data: data})
			if failure {
				storage.journal.file = &failingJournalFile{journalFile: gate.journalFile, syncErr: io.ErrUnexpectedEOF}
			}
			driver.OnReceive(ctx)
			if !failure {
				waitStorageSave(t, gate.entered)
				require.Nil(t, driver.node.configuration)
				require.EqualValues(t, 1, driver.applied)
				require.Empty(t, ctx.system.box.replies, "联合记录未发布前不能确认或应用")
				close(gate.resume)
				waitStorageSave(t, driver.operations.active.done)
				require.Nil(t, driver.node.configuration, "真实 Sync 返回仍不等于 Actor 发布")
			}
			receiveOperation(t, driver, ctx)
			if failure {
				require.Error(t, driver.operations.status.Err)
				require.Nil(t, driver.node)
				require.Empty(t, ctx.system.box.replies)
				require.Nil(t, storage.pending)
				return
			}
			require.EqualValues(t, 2, driver.applied)
			require.Equal(t, []uint64{4, 5}, driver.node.quorum().incoming)
			require.Equal(t, []uint64{1, 2, 3}, driver.node.quorum().outgoing)
			ack, err := DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
			require.NoError(t, err)
			require.False(t, ack.Reject)
			require.EqualValues(t, 2, ack.Match)
			// 释放模拟传输的本地写出占用，再由原 Learner 补齐稳定完成记录。
			for _, write := range driver.pending {
				driver.written(ctx, raftWriteDone{lifetime: driver.lifetime, write: write})
			}
			ctx.sender = &proposalRouteRef{id: 4}
			driver.opts.Routes[4] = ctx.sender
			ctx.message = configurationDriverWire(t, driver.node, 4, 4, 3, RaftEntry{Index: 3, Term: 4, Type: RaftEntryConfigurationFinal, Data: data})
			driver.OnReceive(ctx)
			receiveOperation(t, driver, ctx)
			require.NoError(t, driver.err)
			require.EqualValues(t, 3, driver.applied)
			require.True(t, driver.runtimeStatus().Removed)
			require.False(t, driver.runtimeStatus().Learner)
			require.EqualValues(t, 2, driver.node.configurationVersion())
			require.Empty(t, driver.node.quorum().outgoing)
			ack, err = DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
			require.NoError(t, err)
			require.EqualValues(t, 3, ack.Match)
		})
	}
}

func TestRaftActorConfiguration_PeriodicCampaignUsesPublishedRole(t *testing.T) {
	for _, role := range []string{"promoted", "demoted", "removed", "joint"} {
		for _, asynchronous := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/async=%t", role, asynchronous), func(t *testing.T) {
				config := knownConfigurationConfig()
				config.NodeID = 4
				if role == "demoted" || role == "removed" {
					config.NodeID = 1
				}
				voters, learners := []uint64{4, 5}, []uint64{1, 2, 3}
				if role == "removed" {
					learners = []uint64{2, 3}
				}
				data, err := encodeRaftConfigurationChange(config, voters, learners)
				require.NoError(t, err)
				path := filepath.Join(t.TempDir(), "role.wal")
				storage, err := CreateRaftStorage(path, config)
				require.NoError(t, err)
				entries := []RaftEntry{{Index: 1, Term: 1}, {Index: 2, Term: 1, Type: RaftEntryConfiguration, Data: data}}
				if role != "joint" {
					entries = append(entries, RaftEntry{Index: 3, Term: 1, Type: RaftEntryConfigurationFinal, Data: data})
				}
				require.NoError(t, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: uint64(len(entries))}, Entries: entries}))
				require.NoError(t, storage.Close())
				driver, ctx := startConfigurationDriver(t, path, config)
				require.NoError(t, driver.err)
				driver.electionDeadline = time.Time{}
				before := driver.node.hard
				if asynchronous {
					ctx.message = raftActorTick{lifetime: driver.lifetime}
					driver.OnReceive(ctx)
					receiveOperation(t, driver, ctx)
				} else {
					driver.tick(ctx, time.Now())
				}
				require.NoError(t, driver.err)
				if role == "promoted" || role == "joint" {
					require.Equal(t, RaftCandidate, driver.node.role)
					require.Equal(t, before.Term+1, driver.node.hard.Term)
					require.Equal(t, config.NodeID, driver.node.hard.Vote)
					request, err := DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
					require.NoError(t, err)
					require.Equal(t, RaftVoteRequest, request.Type)
				} else {
					require.Equal(t, before, driver.node.hard)
					require.Equal(t, RaftFollower, driver.node.role)
					require.Empty(t, ctx.system.box.replies)
				}
			})
		}
	}
}

func TestRaftActorConfiguration_RegisteredRequestDuringPersistence(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftAppendRequest, RaftVoteRequest} {
		t.Run(fmt.Sprint(kind), func(t *testing.T) {
			driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1, 2}, []uint64{3})
			ctx.message = incomingWire(t, driver, RaftVoteRequest)
			driver.OnReceive(ctx)
			waitStorageSave(t, gate.entered)
			old := driver.operations.active
			packet := RaftMessage{Cluster: driver.node.cluster, Type: kind, From: 3, To: 1, Term: 100, Index: 1, LogTerm: 1}
			if kind == RaftAppendRequest {
				packet.Request = 100
			}
			data, err := EncodeRaftPacket(packet)
			require.NoError(t, err)
			ctx.sender, ctx.message = driver.opts.Routes[3], &RaftWire{Data: data}
			driver.OnReceive(ctx)
			require.True(t, old.incoming.revoked)
			require.EqualValues(t, 100, driver.node.termHint)
			require.EqualValues(t, 1, driver.node.hard.Term)
			require.False(t, driver.node.quorum().voter(3), "接纳已登记请求不能提前晋升发送方")
			close(gate.resume)
			receiveOperation(t, driver, ctx)
			receiveOperation(t, driver, ctx)
			require.NoError(t, driver.err)
			require.EqualValues(t, 100, driver.node.hard.Term)
			response, err := DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
			require.NoError(t, err)
			require.EqualValues(t, 100, response.Term, "不得再发送原在途请求的低任期应答")
			require.Empty(t, ctx.system.box.replies)
		})
	}
}

func TestRaftActorConfiguration_LearnerVoteRemainsOnePerTerm(t *testing.T) {
	for _, asynchronous := range []bool{false, true} {
		t.Run(fmt.Sprint(asynchronous), func(t *testing.T) {
			config := knownConfigurationConfig()
			config.NodeID = 4
			path := filepath.Join(t.TempDir(), "vote.wal")
			storage, err := CreateRaftStorage(path, config)
			require.NoError(t, err)
			require.NoError(t, storage.Close())
			driver, ctx := startConfigurationDriver(t, path, config)
			require.NoError(t, driver.err)
			for _, from := range []uint64{5, 2} {
				packet := RaftMessage{Cluster: driver.node.cluster, Type: RaftVoteRequest, From: from, To: 4, Term: 2}
				data, err := EncodeRaftPacket(packet)
				require.NoError(t, err)
				ctx.sender = driver.opts.Routes[from]
				if asynchronous {
					ctx.message = &RaftWire{Data: data}
					driver.OnReceive(ctx)
					receiveOperation(t, driver, ctx)
				} else {
					driver.receive(ctx, data, time.Now())
				}
				for _, write := range driver.pending {
					driver.written(ctx, raftWriteDone{lifetime: driver.lifetime, write: write})
				}
				response, err := DecodeRaftPacket(operationReply(t, ctx).(*RaftWire).Data)
				require.NoError(t, err)
				require.Equal(t, from != 5, response.Reject)
				require.EqualValues(t, 5, driver.node.hard.Vote)
				require.False(t, driver.node.quorum().voter(4))
				require.False(t, driver.node.quorum().voter(5))
			}
		})
	}
}

func TestRaftRuntimeGet_ConfigurationRestartsConfirmation(t *testing.T) {
	driver, ctx, network := newReadDriver(t, 3)
	driver.get(ctx, RaftRuntimeGet{Key: "owner"}, time.Now())
	driver.checkReads(ctx)
	old, deadline := driver.readRequest, driver.reads[0].deadline
	probe, err := DecodeRaftPacket(ctx.system.mailbox.envelopes[0].Message().(*RaftWire).Data)
	require.NoError(t, err)
	response, err := network.nodes[probe.To].Step(probe)
	require.NoError(t, err)
	_, _, err = driver.node.proposeConfiguration([]uint64{1, 2}, []uint64{3})
	require.NoError(t, err)
	require.Nil(t, driver.node.read)
	for _, write := range driver.readPending {
		driver.written(ctx, raftWriteDone{lifetime: driver.lifetime, write: write})
	}
	driver.checkReads(ctx)
	require.Greater(t, driver.readRequest, old)
	require.Equal(t, deadline, driver.reads[0].deadline)
	_, err = driver.node.Step(response[0])
	require.NoError(t, err)
	driver.checkReads(ctx)
	require.Empty(t, ctx.replies, "旧轮次多数派应答不能完成新确认")
	probe, err = DecodeRaftPacket(ctx.system.mailbox.envelopes[2].Message().(*RaftWire).Data)
	require.NoError(t, err)
	response, err = network.nodes[probe.To].Step(probe)
	require.NoError(t, err)
	_, err = driver.node.Step(response[0])
	require.NoError(t, err)
	driver.checkReads(ctx)
	require.Len(t, ctx.replies, 1)
	require.NoError(t, ctx.replies[0].Err)
	require.Zero(t, driver.readRequest)
}

func TestRaftActorConfiguration_SnapshotRejectsBeforeTermAndBudget(t *testing.T) {
	for _, invalid := range []string{"sender", "member", "token", "configuration"} {
		t.Run(invalid, func(t *testing.T) {
			network := configurationSnapshotNetwork(t, false, 0)
			snapshot, err := network.nodes[4].Snapshot()
			require.NoError(t, err)
			body, _, err := splitRaftSnapshot(snapshot)
			require.NoError(t, err)
			driver, ctx, gate := newIncomingConfigurationDriver(t, []uint64{1, 2, 3}, []uint64{4, 5})
			close(gate.resume)
			progress := *network.nodes[4].configuration
			progress.stable.GroupID = driver.node.config.GroupID
			snapshot.Data = append(raftSnapshotPrefix(snapshot.Index, snapshot.Term, encodeRaftCheckpointConfiguration(&progress)), body...)
			driver.opts.Routes[4] = &proposalRouteRef{id: 4}
			ctx.sender = driver.opts.Routes[4]
			packet := configurationSnapshotPacket(t, RaftMessage{Cluster: driver.node.cluster, From: 4, To: 1, Term: 99, Request: 1, Index: snapshot.Index, LogTerm: snapshot.Term, Snapshot: &snapshot})
			switch invalid {
			case "sender":
				ctx.sender = driver.opts.Routes[2]
			case "member":
				packet.ID.From = 99
				driver.opts.Routes[99] = &proposalRouteRef{id: 99}
				ctx.sender = driver.opts.Routes[99]
			case "token":
				packet.ID.Cluster[0] ^= 1
			case "configuration":
				packet.Data = bytes.Clone(packet.Data)
				packet.Data[raftSnapshotHeaderBytes+8] ^= 1
			}
			wire, err := EncodeSnapshotPacket(packet)
			require.NoError(t, err)
			hard, role, hint := driver.node.hard, driver.node.role, driver.node.termHint
			driver.receive(ctx, wire, time.Now())
			require.Equal(t, hard, driver.node.hard)
			require.Equal(t, role, driver.node.role)
			require.Equal(t, hint, driver.node.termHint)
			require.Equal(t, SnapshotTransferUsage{}, driver.transfer.budget.Usage())
			require.Empty(t, ctx.system.box.replies)
		})
	}
}
