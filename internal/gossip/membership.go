package gossip

import (
	"slices"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/kercylan98/vivid/internal/gossip/memberlist"
	"github.com/kercylan98/vivid/internal/gossip/versionvector"
)

type membershipProbe struct {
	sequence uint64
	deadline time.Time
}

// membershipHistory 不保存永久实例黑名单。未知记录必须重新核实地址当前实例，才可安全丢弃历史。
// 只在 Actor 线程访问；登记按 MemberLimit 有界，未完成核实按 MaxConcurrentProbes 有界。
type membershipHistory struct {
	addresses map[string]string
	confirmed map[string]time.Time
	pending   map[string]membershipProbe
	sequence  uint64
	cursor    uint64
	nextSweep time.Time
}

func newMembershipHistory() *membershipHistory {
	return &membershipHistory{addresses: make(map[string]string), confirmed: make(map[string]time.Time), pending: make(map[string]membershipProbe)}
}

func (a *Actor) membershipHistory() *membershipHistory {
	if a.history == nil {
		a.history = newMembershipHistory()
	}
	return a.history
}

func (a *Actor) requestMembership(ctx vivid.ActorContext, info *endpoint.Information) {
	if a.stopping || info.ID() == a.info.ID() || info.ActorRef.GetAddress() == a.info.ActorRef.GetAddress() || info.Status == endpoint.StatusRemoved {
		return
	}
	h := a.membershipHistory()
	address := info.ActorRef.GetAddress()
	now := time.Now()
	if previous, exists := h.pending[address]; exists && now.Before(previous.deadline) {
		return
	}
	delete(h.pending, address)
	if len(h.pending) >= a.opts.MaxConcurrentProbes || h.addresses[address] == "" && a.view.Members().Len() >= a.opts.MemberLimit {
		return
	}
	h.sequence++
	if h.sequence == 0 {
		h.sequence++
	}
	h.pending[address] = membershipProbe{sequence: h.sequence, deadline: now.Add(a.opts.ProbeTimeout)}
	ctx.Tell(info.ActorRef, &gossipmessages.MembershipRequest{ClusterName: a.opts.Name, OriginID: a.info.ID(), Sequence: h.sequence})
	a.recordTraffic(address, "dispatch", "remoting", "membership_request", "DISCOVER_NEW_NODE")
}

func (a *Actor) onMembershipRequest(ctx vivid.ActorContext, request *gossipmessages.MembershipRequest) {
	if request == nil || request.ClusterName != a.opts.Name || request.OriginID == "" || request.Sequence == 0 ||
		ctx.Sender() == nil || a.info.Status == endpoint.StatusNone {
		return
	}
	a.recordTraffic(ctx.Sender().GetAddress(), "receive", "remoting", "membership_request", "DISCOVER_NEW_NODE")
	a.recordTraffic(ctx.Sender().GetAddress(), "dispatch", "remoting", "membership_response", "DISCOVER_NEW_NODE")
	ctx.Reply(&gossipmessages.MembershipResponse{ClusterName: a.opts.Name, OriginID: request.OriginID, Sequence: request.Sequence,
		Info: a.info.Clone(), Revision: a.view.Version().Get(a.info.ID())})
}

func (a *Actor) onMembershipResponse(ctx vivid.ActorContext, response *gossipmessages.MembershipResponse) {
	if response == nil || response.ClusterName != a.opts.Name || response.OriginID != a.info.ID() || response.Sequence == 0 ||
		a.stopping || response.Info == nil || response.Info.ActorRef == nil || ctx.Sender() == nil || !ctx.Sender().Equals(response.Info.ActorRef) {
		return
	}
	address := response.Info.ActorRef.GetAddress()
	probe, exists := a.membershipHistory().pending[address]
	if !exists || probe.sequence != response.Sequence || !time.Now().Before(probe.deadline) {
		return
	}
	if a.validMember(response.Info) && response.Revision != 0 {
		a.recordTraffic(address, "receive", "remoting", "membership_response", "DISCOVER_NEW_NODE")
	}
	delete(a.history.pending, address)
	a.confirmMember(response.Info, response.Revision, time.Now())
	if a.membersChanged {
		a.publishMembersChanged(ctx)
	}
}

func (a *Actor) confirmMember(info *endpoint.Information, revision uint64, now time.Time) {
	if !a.validMember(info) || revision == 0 || info.ID() == a.info.ID() || info.Status == endpoint.StatusRemoved ||
		info.ActorRef.GetAddress() == a.info.ActorRef.GetAddress() {
		return
	}
	h := a.membershipHistory()
	address := info.ActorRef.GetAddress()
	previous := h.addresses[address]
	if previous != "" && previous != info.ID() {
		// 新鲜应答确认当前地址的启动身份，不能按随机 ID 或远端墙钟判断新旧。
		a.removeMembers(map[string]bool{previous: true})
	}
	if a.view.Members().Get(info.ID()) == nil && a.view.Members().Len() >= a.opts.MemberLimit {
		return
	}
	version := versionvector.New()
	version.Update(info.ID(), revision)
	a.mergeMember(info, version)
	h.addresses[address], h.confirmed[info.ID()] = info.ID(), now
}

func (a *Actor) considerMember(ctx vivid.ActorContext, info *endpoint.Information, version *versionvector.VersionVector) bool {
	if !a.validMember(info) || version.Get(info.ID()) == 0 || info.ID() == a.info.ID() {
		return false
	}
	if a.view.Members().Get(info.ID()) != nil {
		return a.mergeMember(info, version)
	}
	a.requestMembership(ctx, info)
	return false
}

func (a *Actor) considerMembers(ctx vivid.ActorContext, members *memberlist.MemberList, version *versionvector.VersionVector) {
	// 轮换转发线索的起点，有限核实额度不能永远被列表前部的离线地址占据。
	length := members.Len()
	if length == 0 {
		return
	}
	a.membershipHistory()
	start := int(a.history.cursor % uint64(length))
	a.history.cursor += uint64(a.opts.MaxConcurrentProbes)
	for i := 0; i < length; i++ {
		member := members.At((start + i) % length)
		a.considerMember(ctx, &member, version)
	}
}

func (a *Actor) removeMembers(ids map[string]bool) {
	for id := range ids {
		if a.exchange != nil {
			delete(a.exchange.peers, id)
			a.exchange.changes = slices.DeleteFunc(a.exchange.changes, func(change gossipmessages.Change) bool { return change.Info.ID() == id })
		}
		if a.udp != nil {
			a.udp.forget(id)
		}
		if member := a.view.Members().Get(id); member != nil {
			address := member.ActorRef.GetAddress()
			delete(a.history.addresses, address)
			delete(a.history.pending, address)
			if a.reachability != nil {
				delete(a.reachability.pending, address)
				delete(a.reachability.attempts, address)
			}
		}
		delete(a.history.confirmed, id)
		a.view.Version().Remove(id)
		if a.reachability != nil {
			a.reachability.forget(id)
		}
	}
	a.view.Members().Remove(ids)
	a.outboundView, a.snapshot = nil, nil
	a.membersChanged = true
}

func (a *Actor) pruneMembers(ctx vivid.ActorContext, now time.Time) {
	if a.stopping || a.history == nil {
		return
	}
	for address, pending := range a.history.pending {
		if !now.Before(pending.deadline) {
			delete(a.history.pending, address)
		}
	}
	if now.Before(a.history.nextSweep) {
		return
	}
	// 大视图无需每个 Gossip 周期扫描整表；只保留一个本地清理时间。
	interval := min(a.opts.MemberRetention/4, time.Minute)
	a.history.nextSweep = now.Add(interval)
	var expired map[string]bool
	for id, confirmed := range a.history.confirmed {
		if now.Sub(confirmed) >= a.opts.MemberRetention {
			if expired == nil {
				expired = make(map[string]bool)
			}
			expired[id] = true
		}
	}
	if len(expired) > 0 {
		a.removeMembers(expired)
		a.publishMembersChanged(ctx)
	}
}
