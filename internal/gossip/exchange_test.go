package gossip

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip/endpoint"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/kercylan98/vivid/internal/gossip/versionvector"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExchangeDigestAndDeltas(t *testing.T) {
	a, b, _, bctx := newPongAckActors()
	before := a.currentOutboundView()
	records := b.view.Members().List()
	slices.Reverse(records)
	b.view.members = memberRecords(records)
	b.outboundView = nil
	require.Equal(t, before.digest, b.currentOutboundView().digest, "成员顺序不影响摘要")
	for i := range 40 {
		info := reachableMember(fmt.Sprintf("node-%d:10001", i))
		a.recordExchangeChange(info, 1)
	}
	require.Len(t, a.exchange.changes, 32)
	ping := a.prepareExchange(b.info.ActorRef, gossipmessages.GossipTypeCycleSYNC)
	require.True(t, ping.Lightweight)
	require.Nil(t, ping.MemberList)
	require.Nil(t, ping.Version)
	require.Len(t, ping.Changes, exchangeChangesLimit)
	a.membershipHistory().addresses[b.info.ActorRef.GetAddress()] = b.info.ID()
	a.observeExchange(b.info, before.digest)
	assert.Empty(t, a.prepareExchange(b.info.ActorRef, gossipmessages.GossipTypeCycleSYNC).Changes)
	ping.Changes = nil
	b.onExchange(bctx, ping)
	require.IsType(t, &gossipmessages.PongAck{}, bctx.reply)
	assert.Nil(t, ping.MemberList, "接收方不能修改发送快照")
}

func TestExchangeDeltaAndRepair(t *testing.T) {
	a, b, actx, _ := newPongAckActors()
	changed := b.info.Clone()
	changed.Status = endpoint.StatusLeaving
	ping := b.prepareExchange(a.info.ActorRef, gossipmessages.GossipTypeCycleSYNC)
	ping.Changes = []gossipmessages.Change{{Info: changed, Revision: 2}}
	a.onExchange(actx, ping)
	require.Equal(t, endpoint.StatusLeaving, a.view.Members().Get(b.info.ID()).Status)
	require.EqualValues(t, 2, a.view.Version().Get(b.info.ID()))
	// 状态增量丢失后，摘要不一致只产生有界的可靠修复。
	ctx := &exchangeRepairContext{tombstoneContext: &tombstoneContext{ref: a.info.ActorRef}}
	a.exchange = nil
	now := time.Now()
	a.repairExchange(ctx, changed, [32]byte{1}, now)
	require.Empty(t, ctx.sent, "先给增量一段收敛窗口")
	a.repairExchange(ctx, changed, [32]byte{1}, now.Add(time.Second))
	require.Len(t, ctx.sent, 1)
	require.NotNil(t, ctx.sent[0].MemberList)
	require.NotNil(t, ctx.sent[0].Version)
	a.repairExchange(ctx, changed, [32]byte{1}, now.Add(1100*time.Millisecond))
	require.Len(t, ctx.sent, 1, "重复摘要不能触发修复风暴")
	unknown := reachableMember("unknown:10001")
	a.repairExchange(ctx, unknown, [32]byte{1}, now.Add(time.Minute))
	require.Len(t, a.exchange.peers, 1, "未知源不能分配修复登记")
}

type exchangeRepairContext struct {
	*tombstoneContext
	sent []*gossipmessages.Ping
}

func (c *exchangeRepairContext) Tell(_ vivid.ActorRef, message vivid.Message) {
	if ping, ok := message.(*gossipmessages.Ping); ok {
		c.sent = append(c.sent, ping)
	}
}

// BenchmarkGossipExchangeEncode 测量完整字段编码，包含编码缓冲获取与归还，不含网络。
func BenchmarkGossipExchangeEncode(b *testing.B) {
	for _, members := range []int{5, 100, 1000} {
		for _, mode := range []string{"full", "digest", "delta4"} {
			b.Run(fmt.Sprintf("members%d/%s", members, mode), func(b *testing.B) {
				a, _, _, _ := newPongAckActors()
				for _, info := range a.view.Members().List() {
					info.ActorRef = &exchangeCodecRef{tombstoneRef: tombstoneRef{address: info.ActorRef.GetAddress()}}
					a.view.Members().Upsert(info)
					if info.ID() == a.info.ID() {
						a.info = info
					}
				}
				for i := 2; i < members; i++ {
					info := reachableMember(fmt.Sprintf("node-%d:10001", i))
					info.ActorRef = &exchangeCodecRef{tombstoneRef: tombstoneRef{address: info.ActorRef.GetAddress()}}
					a.mergeMember(info, func() *versionvector.VersionVector { v := versionvector.New(); v.Update(info.ID(), 1); return v }())
				}
				a.outboundView = nil
				ping := a.preparePing(gossipmessages.GossipTypeCycleSYNC)
				if mode != "full" {
					ping = a.prepareExchange(a.info.ActorRef, gossipmessages.GossipTypeCycleSYNC)
					ping.Changes = nil
				}
				if mode == "delta4" {
					for _, info := range a.view.Members().List()[:min(4, members)] {
						ping.Changes = append(ping.Changes, gossipmessages.Change{Info: info, Revision: a.view.Version().Get(info.ID())})
					}
				}
				writer := serialization.GetWriter()
				require.NoError(b, writer.Write(ping).Err())
				wireBytes := len(writer.Bytes())
				serialization.PutWriter(writer)
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					w := serialization.GetWriter()
					if err := w.Write(ping).Err(); err != nil {
						b.Fatal(err)
					}
					serialization.PutWriter(w)
				}
				b.ReportMetric(float64(wireBytes), "wire-B/op")
			})
		}
	}
}
