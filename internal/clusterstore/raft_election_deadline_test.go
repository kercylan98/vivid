package clusterstore

import (
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func deadlineDriver(t *testing.T, node *RaftNode) (*RaftActor, *operationTestContext) {
	t.Helper()
	budget, err := NewSnapshotTransferBudget(SnapshotTransferLimits{})
	require.NoError(t, err)
	transfer, err := NewRaftSnapshotTransfer(node, budget)
	require.NoError(t, err)
	routes := make(map[uint64]vivid.ActorRef)
	for _, id := range node.members {
		routes[id] = &proposalRouteRef{id: id}
	}
	ctx := &operationTestContext{self: routes[node.config.NodeID], scheduler: new(electionTestScheduler), system: &operationTestSystem{
		box: &operationTestMailbox{replies: make(chan vivid.Envelop, 32)}, notifications: make(chan vivid.Message, 32)}}
	driver := &RaftActor{opts: RaftActorOptions{Config: node.config, Routes: routes, HeartbeatInterval: time.Millisecond, ElectionMin: time.Second, ElectionMax: 2 * time.Second, MaxPendingBytes: 16 << 20},
		node: node, lifetime: &raftActorLifetime{}, transfer: transfer, pending: make(map[uint64]*raftWrite), readPending: make(map[uint64]*raftWrite)}
	t.Cleanup(transfer.Close)
	return driver, ctx
}

func TestRaftElectionDeadline_RejectedHigherTermDoesNotPostpone(t *testing.T) {
	for _, role := range []RaftRole{RaftFollower, RaftCandidate, RaftLeader} {
		t.Run(fmt.Sprint(role), func(t *testing.T) {
			network := newRaftNetwork(t, 3)
			network.campaign(t, 1)
			network.drain(t)
			node := network.nodes[1]
			driver, ctx := deadlineDriver(t, node)
			deadline := time.Now().Add(time.Second)
			driver.electionDeadline = deadline
			node.role = role
			// 高任期候选者缺少本地已提交空操作，拒绝选票仍必须持久化更高任期。
			message := RaftMessage{Cluster: node.cluster, Type: RaftVoteRequest, From: 2, To: 1, Term: node.hard.Term + 1}
			data, err := EncodeRaftPacket(message)
			require.NoError(t, err)
			ctx.sender = driver.opts.Routes[2]
			driver.receive(ctx, data, deadline.Add(-time.Millisecond))
			require.NoError(t, driver.available())
			require.Equal(t, message.Term, node.hard.Term)
			require.Zero(t, node.hard.Vote)
			require.Equal(t, RaftFollower, node.role)
			require.Equal(t, deadline, driver.electionDeadline, "拒票和退位都不能为落后候选者续期")
		})
	}
}

func TestRaftElectionDeadline_GrantedVoteAndLeaderActivityPostpone(t *testing.T) {
	for _, kind := range []RaftMessageType{RaftVoteRequest, RaftAppendRequest} {
		t.Run(fmt.Sprint(kind), func(t *testing.T) {
			network := newRaftNetwork(t, 3)
			driver, ctx := deadlineDriver(t, network.nodes[1])
			now := time.Now()
			driver.electionDeadline = now.Add(-time.Second)
			message := RaftMessage{Cluster: driver.node.cluster, Type: kind, From: 2, To: 1, Term: 1}
			if kind == RaftAppendRequest {
				message.Request = 1
			}
			data, err := EncodeRaftPacket(message)
			require.NoError(t, err)
			ctx.sender = driver.opts.Routes[2]
			driver.receive(ctx, data, now)
			require.NoError(t, driver.available())
			require.True(t, driver.electionDeadline.After(now), "授票和有效 Leader 活动必须重新等待选举")
		})
	}
}

func TestRaftConfigurationRetirement_RejectedStaleElectionStillTicks(t *testing.T) {
	network := newRaftConfigurationNetwork(t, []uint64{1}, []uint64{2})
	network.campaign(t, 1)
	network.drain(t)
	old := network.nodes[1]
	joint, out, err := old.proposeConfiguration([]uint64{2}, nil)
	require.NoError(t, err)
	network.queue = out
	network.drain(t)
	_, _, err = old.completeConfiguration()
	require.NoError(t, err) // 最终记录仅保存在旧 Leader，新 voter 只有联合记录。
	old.follow(0)
	driver, ctx := deadlineDriver(t, old)
	now := time.Now()
	driver.electionDeadline = now
	newVoter := network.nodes[2]
	last, err := newVoter.storage.LastIndex()
	require.NoError(t, err)
	term, err := newVoter.storage.Term(last)
	require.NoError(t, err)
	request := RaftMessage{Cluster: old.cluster, Type: RaftVoteRequest, From: 2, To: 1, Term: old.hard.Term + 1, Index: last, LogTerm: term}
	data, err := EncodeRaftPacket(request)
	require.NoError(t, err)
	ctx.sender = driver.opts.Routes[2]
	driver.receive(ctx, data, now.Add(-time.Millisecond))
	require.Zero(t, old.hard.Vote)
	require.Equal(t, now, driver.electionDeadline)
	<-ctx.system.box.replies // 丢弃明确拒绝新 voter 的应答。
	clear(driver.pending)
	driver.tick(ctx, now)
	require.NoError(t, driver.available())
	require.Equal(t, RaftCandidate, old.role, "正常计时通知须让最新日志持有者自动竞选")
	message := <-ctx.system.box.replies
	packet, err := DecodeRaftPacket(message.Message().(*RaftWire).Data)
	require.NoError(t, err)
	require.Equal(t, RaftVoteRequest, packet.Type)
	network.queue = []RaftMessage{packet}
	drainConfigurationNetwork(t, network)
	require.Greater(t, old.hard.Commit, joint)
	require.Equal(t, RaftFollower, old.role)
	require.Empty(t, newVoter.quorum().outgoing)
	// 新 voter 已保存最终记录，可在没有旧节点的情况下自动竞选并发布完成配置。
	driver, ctx = deadlineDriver(t, newVoter)
	driver.electionDeadline = now
	driver.tick(ctx, now)
	require.NoError(t, driver.available())
	require.Equal(t, RaftLeader, newVoter.role)
	require.EqualValues(t, 2, newVoter.configurationVersion())
}
