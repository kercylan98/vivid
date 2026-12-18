package clusterstore

import (
	"encoding/hex"

	"github.com/kercylan98/vivid/pkg/observability"
)

// 只在邮箱边界采样queue及已完成状态，不在后台持久化期间读取可变node状态。
func (a *RaftActor) publishQueuePressure() {
	o := a.opts.Observation
	if !o.Enabled() {
		return
	}
	q := a.operations
	group, _ := RaftControlGroup(a.opts.Config)
	id := hex.EncodeToString(group[:])
	if q == nil || q.closing {
		o.RemovePressure(observability.PressureStoreQueue, id)
		return
	}
	s := observability.PressureSnapshot{Component: observability.PressureStoreQueue, InstanceID: id, Group: group, Availability: observability.Available, PendingItems: int64(q.count), PendingBytes: int64(q.bytes), CapacityItems: maxRaftOperations, CapacityBytes: maxRaftOperationBytes, ItemsKnown: true, BytesKnown: true, CapacityItemsKnown: true, CapacityBytesKnown: true, OldestKnown: true, AgeOrigin: observability.AgeAdmitted}
	if q.active != nil && !q.active.request.admitted.IsZero() {
		s.PendingItems++
		s.OldestAt = q.active.request.admitted
	}
	if q.count > 0 {
		at := q.queue[q.head].admitted
		if s.OldestAt.IsZero() || at.Before(s.OldestAt) {
			s.OldestAt = at
		}
	}
	if s.PendingItems > 0 && s.OldestAt.IsZero() {
		s.OldestKnown = false
	}
	o.UpdatePressure(s)
}
