package gossip

import (
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/kercylan98/vivid/internal/gossip/memberlist"
	"github.com/kercylan98/vivid/internal/gossip/versionvector"
	"github.com/stretchr/testify/require"
)

type membershipContext struct {
	*tombstoneContext
	sender vivid.ActorRef
	sent   []vivid.Message
}

func (c *membershipContext) Sender() vivid.ActorRef { return c.sender }
func (c *membershipContext) Tell(_ vivid.ActorRef, message vivid.Message) {
	c.sent = append(c.sent, message)
}

func TestMembership_ReclaimsAndRevalidates(t *testing.T) {
	a, stable := newViewStableActor(endpoint.StatusUp)
	a.history = newMembershipHistory()
	a.opts.MemberRetention = time.Minute
	ctx := &membershipContext{tombstoneContext: &stable.tombstoneContext}
	old := reachableMember("remote:10002")
	now := time.Now()
	a.confirmMember(old, 2, now.Add(-time.Minute))
	a.publishMembersChanged(ctx)
	snapshot, outbound := a.currentSnapshot(), a.currentOutboundView()
	a.pruneMembers(ctx, now)
	require.Nil(t, a.view.Members().Get(old.ID()))
	require.Zero(t, a.view.Version().Get(old.ID()))
	require.Empty(t, a.history.confirmed)
	require.Empty(t, a.history.addresses)
	require.Equal(t, 2, snapshot.Len(), "回收不修改已有快照")
	require.NotNil(t, outbound.members.Get(old.ID()), "回收不修改在途发送视图")
	version := versionvector.New()
	version.Update(old.ID(), 100)
	members := memberlist.New(nil, *old)
	for range 3 {
		a.onPing(ctx, gossipmessages.NewPing(a.opts.Name, gossipmessages.GossipTypeCycleSYNC, old, members, version))
		a.onPong(ctx, gossipmessages.NewPong(a.opts.Name, gossipmessages.GossipTypeCycleSYNC, old, members, version))
	}
	require.Nil(t, a.view.Members().Get(old.ID()), "迟到直接和转发视图都不能重新导入旧实例")
	require.Len(t, a.history.pending, 1)
	probe := a.history.pending[old.ActorRef.GetAddress()]
	next := reachableMember(old.ActorRef.GetAddress())
	next.CreatedAt = old.CreatedAt.Add(-time.Hour)
	response := &gossipmessages.MembershipResponse{ClusterName: a.opts.Name, OriginID: a.info.ID(), Sequence: probe.sequence, Info: next, Revision: 1}
	ctx.sender = next.ActorRef
	a.onMembershipResponse(ctx, response)
	require.Equal(t, next, a.view.Members().Get(next.ID()), "核实当前实例不按远端时钟排序")
	require.Nil(t, a.view.Members().Get(old.ID()))
	a.onMembershipResponse(ctx, &gossipmessages.MembershipResponse{ClusterName: a.opts.Name, OriginID: a.info.ID(), Sequence: probe.sequence, Info: old, Revision: 100})
	require.Nil(t, a.view.Members().Get(old.ID()), "已消费的响应不能覆盖当前实例")
}

func TestMembership_ResponseIsolation(t *testing.T) {
	for _, scenario := range []string{"origin", "sequence", "deadline", "sender", "cluster", "removed", "stopping", "zero_version"} {
		t.Run(scenario, func(t *testing.T) {
			a, stable := newViewStableActor(endpoint.StatusUp)
			a.history = newMembershipHistory()
			remote := reachableMember("remote:10002")
			ctx := &membershipContext{tombstoneContext: &stable.tombstoneContext, sender: remote.ActorRef}
			a.requestMembership(ctx, remote)
			probe := a.history.pending[remote.ActorRef.GetAddress()]
			response := &gossipmessages.MembershipResponse{ClusterName: a.opts.Name, OriginID: a.info.ID(), Sequence: probe.sequence, Info: remote, Revision: 1}
			switch scenario {
			case "origin":
				response.OriginID = "old-local"
			case "sequence":
				response.Sequence++
			case "deadline":
				probe.deadline = time.Now()
				a.history.pending[remote.ActorRef.GetAddress()] = probe
			case "sender":
				ctx.sender = a.info.ActorRef
			case "cluster":
				response.ClusterName = "other"
			case "removed":
				remote.Status = endpoint.StatusRemoved
			case "stopping":
				a.stopping = true
			case "zero_version":
				response.Revision = 0
			}
			a.onMembershipResponse(ctx, response)
			require.Nil(t, a.view.Members().Get(remote.ID()))
			require.Zero(t, a.view.Version().Get(remote.ID()))
		})
	}
}

func TestMembership_CapacityAndRestartHistory(t *testing.T) {
	a, stable := newViewStableActor(endpoint.StatusUp)
	a.history = newMembershipHistory()
	a.opts.MemberLimit, a.opts.MaxConcurrentProbes = 2, 1
	ctx := &membershipContext{tombstoneContext: &stable.tombstoneContext}
	var previous string
	for range 10000 {
		remote := reachableMember("remote:10002")
		a.confirmMember(remote, 1, time.Now())
		require.Equal(t, 2, a.view.Members().Len())
		require.Len(t, a.history.confirmed, 1)
		require.Len(t, a.history.addresses, 1)
		if previous != "" {
			require.Zero(t, a.view.Version().Get(previous))
		}
		previous = remote.ID()
	}
	a.requestMembership(ctx, reachableMember("new:10003"))
	require.Empty(t, a.history.pending, "满额不为新地址增加核实登记")
	a.opts.MemberLimit = 10
	for i := range 100 {
		a.requestMembership(ctx, reachableMember(fmt.Sprintf("candidate-%d:10004", i)))
	}
	require.Len(t, a.history.pending, 1)
	require.Len(t, ctx.sent, 1, "核实并发有界，无逐历史实例 goroutine 或等待队列")
}

func TestMembership_DirectRefreshAndPartitionReentry(t *testing.T) {
	a, stable := newViewStableActor(endpoint.StatusUp)
	a.opts.MemberRetention = time.Minute
	a.reachability = newLocalReachability()
	remote := reachableMember("remote:10002")
	ctx := &membershipContext{tombstoneContext: &stable.tombstoneContext, sender: remote.ActorRef}
	now := time.Now()
	confirmed := now.Add(-50 * time.Second)
	a.confirmMember(remote, 1, confirmed)
	version := versionvector.New()
	version.Update(remote.ID(), 1)
	members := memberlist.New(nil, *remote)
	a.onPing(ctx, gossipmessages.NewPing(a.opts.Name, gossipmessages.GossipTypeCycleSYNC, remote, members, version))
	a.onPong(ctx, gossipmessages.NewPong(a.opts.Name, gossipmessages.GossipTypeCycleSYNC, remote, members, version))
	require.Equal(t, confirmed, a.history.confirmed[remote.ID()], "普通入站和转发不能续期")
	sequence := a.reachability.begin(remote.ActorRef, a.view.Members(), now, a.opts.ProbeTimeout, 1)
	a.observeResponse(ctx, remote, sequence+1, a.info.ID(), 1, now)
	require.Equal(t, confirmed, a.history.confirmed[remote.ID()])
	a.observeResponse(ctx, remote, sequence, a.info.ID(), 1, now)
	require.Equal(t, now, a.history.confirmed[remote.ID()], "匹配的新鲜直接应答续期")
	a.observeResponse(ctx, remote, sequence, a.info.ID(), 1, now.Add(time.Second))
	require.Equal(t, now, a.history.confirmed[remote.ID()], "重复响应不能续期")
	a.requestMembership(ctx, reachableMember(remote.ActorRef.GetAddress()))
	oldProbe := a.history.pending[remote.ActorRef.GetAddress()]
	a.pruneMembers(ctx, now.Add(time.Minute))
	require.Nil(t, a.view.Members().Get(remote.ID()))
	require.Empty(t, a.reachability.observations)
	require.Empty(t, a.reachability.attempts)
	require.Empty(t, a.history.pending)
	response := &gossipmessages.MembershipResponse{ClusterName: a.opts.Name, OriginID: a.info.ID(), Sequence: oldProbe.sequence, Info: remote, Revision: 1}
	a.onMembershipResponse(ctx, response)
	require.Nil(t, a.view.Members().Get(remote.ID()), "回收撤销在途核实")
	a.requestMembership(ctx, remote)
	response.Sequence = a.history.pending[remote.ActorRef.GetAddress()].sequence
	a.onMembershipResponse(ctx, response)
	require.NotNil(t, a.view.Members().Get(remote.ID()), "长分区后的存活实例可以重新核实加入")
}
