package gossip

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/kercylan98/vivid/internal/gossip/versionvector"
	"github.com/kercylan98/vivid/pkg/metrics"
)

const exchangeChangesLimit = 8

type exchangePeer struct {
	digest     [32]byte
	repairTime time.Time
}

// exchangeState 仅保留当前成员的确认摘要和最近 32 个变更，不按传播次数增长。
type exchangeState struct {
	peers   map[string]exchangePeer
	changes []gossipmessages.Change
	cursor  uint64
}

func (a *Actor) exchangeState() *exchangeState {
	if a.exchange == nil {
		a.exchange = &exchangeState{peers: make(map[string]exchangePeer)}
	}
	return a.exchange
}

func (a *Actor) recordExchangeChange(info *endpoint.Information, revision uint64) {
	e := a.exchangeState()
	change := gossipmessages.Change{Info: info.Clone(), Revision: revision}
	for i, old := range e.changes {
		if old.Info.ID() == info.ID() {
			e.changes[i] = change
			return
		}
	}
	if len(e.changes) == 32 {
		copy(e.changes, e.changes[1:])
		e.changes[len(e.changes)-1] = change
	} else {
		e.changes = append(e.changes, change)
	}
}

func (a *Actor) prepareExchange(peer vivid.ActorRef, kind string) *gossipmessages.Ping {
	view := a.currentOutboundView()
	e := a.exchangeState()
	ping := &gossipmessages.Ping{ClusterName: a.opts.Name, GossipType: kind, Timestamp: time.Now(), Info: view.info,
		Lightweight: true, Digest: view.digest, Revision: view.version.Get(view.info.ID())}
	memberID := a.membershipHistory().addresses[peer.GetAddress()]
	if e.peers[memberID].digest == view.digest {
		return ping
	}
	if len(e.changes) > 0 {
		count := min(exchangeChangesLimit, len(e.changes))
		ping.Changes = make([]gossipmessages.Change, count)
		for i := range count {
			ping.Changes[i] = e.changes[(int(e.cursor)+i)%len(e.changes)]
		}
		e.cursor += uint64(count)
	}
	return ping
}

func (a *Actor) onExchange(ctx vivid.ActorContext, ping *gossipmessages.Ping) {
	if ping.ClusterName != a.opts.Name || ping.GossipType == gossipmessages.GossipTypeJoin ||
		ping.Revision == 0 || len(ping.Changes) > exchangeChangesLimit || !a.validMember(ping.Info) ||
		a.info.Status == endpoint.StatusNone || a.info.Status == endpoint.StatusJoining {
		return
	}
	a.recordTraffic(ping.Info.ActorRef.GetAddress(), "receive", "remoting", "ping", ping.GossipType)
	version := versionvector.New()
	version.Update(ping.Info.ID(), ping.Revision)
	a.considerMember(ctx, ping.Info, version)
	for _, change := range ping.Changes {
		if change.Info == nil || change.Revision == 0 {
			continue
		}
		version = versionvector.New()
		version.Update(change.Info.ID(), change.Revision)
		a.considerMember(ctx, change.Info, version)
	}
	if a.membersChanged {
		a.publishMembersChanged(ctx)
	}
	a.replyPongAck(ctx, ping)
	a.observeExchange(ping.Info, ping.Digest)
	a.repairExchange(ctx, ping.Info, ping.Digest, time.Now())
}

// repairExchange 对已核实地址按至少一秒间隔发送完整修复，不为不可信摘要创建等待任务。
func (a *Actor) repairExchange(ctx vivid.ActorContext, info *endpoint.Information, digest [32]byte, now time.Time) {
	if a.currentOutboundView().digest == digest || info == nil || a.view.Members().Get(info.ID()) == nil {
		return
	}
	e := a.exchangeState()
	peer := e.peers[info.ID()]
	if peer.repairTime.IsZero() {
		peer.repairTime = now.Add(max(time.Second, a.opts.GossipInterval))
		e.peers[info.ID()] = peer
		return
	}
	if now.Before(peer.repairTime) {
		return
	}
	peer.repairTime = now.Add(max(time.Second, a.opts.GossipInterval))
	e.peers[info.ID()] = peer
	a.count(metrics.GossipFullRepairsTotalCounter, 1)
	ctx.Tell(info.ActorRef, a.preparePing(gossipmessages.GossipTypeCycleSYNC))
	a.recordTraffic(info.ActorRef.GetAddress(), "dispatch", "remoting", "ping", gossipmessages.GossipTypeCycleSYNC)
}

func (a *Actor) observeExchange(info *endpoint.Information, digest [32]byte) {
	if info == nil || a.view.Members().Get(info.ID()) == nil {
		return
	}
	e := a.exchangeState()
	peer := e.peers[info.ID()]
	peer.digest = digest
	e.peers[info.ID()] = peer
}

func hashString(h hash.Hash, s string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(s)))
	h.Write(length[:])
	h.Write([]byte(s))
}

func (v *outboundView) computeDigest() [32]byte {
	members := v.members.List()
	slices.SortFunc(members, func(a, b *endpoint.Information) int { return strings.Compare(a.ID(), b.ID()) })
	h := sha256.New()
	for _, member := range members {
		for _, field := range []string{member.ID(), member.ActorRef.GetAddress(), member.ActorRef.GetPath(), member.DataCenter,
			member.UDPAddress, member.UDPSession, member.Status.String(), strconv.FormatInt(member.CreatedAt.UnixNano(), 10)} {
			hashString(h, field)
		}
		if member.ActorRef.IsVirtual() {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	hashString(h, v.version.Fingerprint())
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}
