package gossip

import (
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/ves"
)

const trafficRecordsLimit = 128

type trafficKey struct{ peer, direction, transport, message, purpose string }
type trafficObservation struct {
	records   map[trafficKey]ves.ClusterGossipTrafficRecord
	start     time.Time
	lastFlush time.Time
	dropped   uint64
}

// recordTraffic 仅在 Actor 线程聚合元数据；未开启时不分配、不发布、不影响协议。
func (a *Actor) recordTraffic(peer, direction, transport, message, purpose string) {
	if !a.opts.ObserveGossipTraffic || peer == "" {
		return
	}
	// 传播原因来自远端协议字段，未知值归入固定桶，避免观测保留任意长字符串。
	switch purpose {
	case "", "JOIN_CLUSTER", "CYCLE_SYNC", "DISCOVER_NEW_NODE", "REMOVE_NODE", "CRITICAL_STATE_CHANGE":
	default:
		purpose = "OTHER"
	}
	now := time.Now()
	if a.traffic == nil {
		a.traffic = &trafficObservation{records: make(map[trafficKey]ves.ClusterGossipTrafficRecord), start: now, lastFlush: now}
	}
	key := trafficKey{peer, direction, transport, message, purpose}
	record, exists := a.traffic.records[key]
	if !exists {
		if len(a.traffic.records) >= trafficRecordsLimit {
			a.traffic.dropped++
			return
		}
		record = ves.ClusterGossipTrafficRecord{PeerAddress: peer, Direction: direction, Transport: transport, Message: message, Purpose: purpose, FirstObservedAt: now}
	}
	record.Count++
	record.LastObservedAt = now
	a.traffic.records[key] = record
}

func (a *Actor) takeTraffic(now time.Time) *ves.ClusterGossipTrafficEvent {
	t := a.traffic
	if t == nil || now.Sub(t.lastFlush) < time.Second || len(t.records) == 0 && t.dropped == 0 {
		return nil
	}
	event := &ves.ClusterGossipTrafficEvent{LocalID: a.info.ID(), LocalAddress: a.info.ActorRef.GetAddress(), WindowStart: t.start, WindowEnd: now, Dropped: t.dropped, Records: make([]ves.ClusterGossipTrafficRecord, 0, len(t.records))}
	for _, record := range t.records {
		event.Records = append(event.Records, record)
	}
	clear(t.records)
	t.dropped, t.start, t.lastFlush = 0, now, now
	return event
}

func (a *Actor) flushTraffic(ctx vivid.ActorContext) {
	if event := a.takeTraffic(time.Now()); event != nil {
		ctx.EventStream().Publish(ctx, *event)
	}
}
