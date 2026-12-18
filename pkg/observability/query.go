package observability

import (
	"encoding/json"
	"io"
	"sort"
	"time"
)

func (o *Observer) availability() Availability {
	if o == nil || o.options.Mode == Off {
		return Disabled
	}
	if o.closed.Load() {
		return Closed
	}
	return Available
}

func (o *Observer) coverageLocked() Coverage {
	c := o.coverage
	c.TruncatedStrings = o.truncatedStrings.Load()
	c.SeriesOverflow = o.seriesOverflow.Load()
	c.BufferItems, c.BufferBytes = o.length+o.errors.length, o.bytes+o.errors.bytes
	if o.length > 0 {
		c.OldestAt = o.events[o.head].event.At
	}
	if o.errors.length > 0 && (c.OldestAt.IsZero() || o.errors.events[o.errors.head].event.At.Before(c.OldestAt)) {
		c.OldestAt = o.errors.events[o.errors.head].event.At
	}
	if o.export != nil {
		c.ExportErrors = o.export.errors.Load()
		c.Exported = o.export.exported.Load()
	}
	return c
}

// SnapshotSystem 返回本地已发布快照；每个字段代表其来源时刻，不是全系统原子业务快照。
func (o *Observer) SnapshotSystem() Snapshot {
	s := Snapshot{At: time.Now(), Availability: o.availability(), Mode: o.Mode()}
	if o == nil || o.options.Mode == Off {
		return s
	}
	o.mu.Lock()
	s.SystemID, s.Coverage = o.id, o.coverageLocked()
	s.Pressures = o.pressureSnapshotsLocked(s.At)
	s.Actors = make([]ActorSnapshot, 0, len(o.actors))
	for _, a := range o.actors {
		if s.At.Sub(a.UpdatedAt) <= o.options.TTL || a.Lifecycle != "stopped" && a.Lifecycle != "killed" {
			s.Actors = append(s.Actors, o.actorSnapshotAt(a, s.At))
		}
	}
	s.Requests = make([]RequestSnapshot, 0, len(o.requests))
	for _, r := range o.requests {
		if s.At.Sub(r.UpdatedAt) <= o.options.TTL {
			s.Requests = append(s.Requests, r)
		}
	}
	o.mu.Unlock()
	sort.Slice(s.Pressures, func(i, j int) bool {
		if s.Pressures[i].Component != s.Pressures[j].Component {
			return s.Pressures[i].Component < s.Pressures[j].Component
		}
		return s.Pressures[i].InstanceID < s.Pressures[j].InstanceID
	})
	// 只在诊断锁内复制最多各 4096 份摘要，指标读取和全部排序在锁外执行。
	o.metrics.Range(func(rawKey, rawMetric any) bool {
		key, m := rawKey.(metricKey), rawMetric.(*metric)
		bounds := make([]int64, len(o.options.DurationBounds))
		for i, b := range o.options.DurationBounds {
			bounds[i] = int64(b)
		}
		row := MetricSnapshot{Kind: key.kind, Phase: key.phase, Layer: key.layer, Outcome: key.outcome, Reason: key.reason, Bounds: bounds, Buckets: make([]uint64, len(bounds)+1)}
		m.mu.Lock()
		row.Count, row.DurationCount, row.DurationSum, row.DurationMax = m.count, m.durations, m.sum, m.max
		copy(row.Buckets, m.buckets)
		m.mu.Unlock()
		s.Metrics = append(s.Metrics, row)
		return true
	})
	sort.Slice(s.Metrics, func(i, j int) bool {
		a, b := s.Metrics[i], s.Metrics[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Phase != b.Phase {
			return a.Phase < b.Phase
		}
		if a.Layer != b.Layer {
			return a.Layer < b.Layer
		}
		if a.Outcome != b.Outcome {
			return a.Outcome < b.Outcome
		}
		return a.Reason < b.Reason
	})
	sort.Slice(s.Actors, func(i, j int) bool { return s.Actors[i].InstanceID < s.Actors[j].InstanceID })
	sort.Slice(s.Requests, func(i, j int) bool { return s.Requests[i].RequestID < s.Requests[j].RequestID })
	return s
}

// InspectActor 按实例 ID 查询；调用方可选择实际路径，但同路径重建时必须检查返回的 InstanceID。
func (o *Observer) InspectActor(id string) (ActorSnapshot, Availability) {
	if o == nil || o.options.Mode < Diagnostics {
		return ActorSnapshot{}, Disabled
	}
	if !validIdentity(id) {
		return ActorSnapshot{}, Unsupported
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if a, ok := o.actors[id]; ok {
		state := Available
		if now.Sub(a.UpdatedAt) > o.options.TTL {
			state = Stale
		}
		return o.actorSnapshotAt(a, now), state
	}
	var latest ActorSnapshot
	for _, a := range o.actors {
		if a.Path == id && (latest.InstanceID == "" || a.UpdatedAt.After(latest.UpdatedAt)) {
			latest = a
		}
	}
	if latest.InstanceID != "" {
		state := Available
		if now.Sub(latest.UpdatedAt) > o.options.TTL {
			state = Stale
		}
		return o.actorSnapshotAt(latest, now), state
	}
	if m, ok := o.missingActors[id]; ok {
		return ActorSnapshot{}, m.state
	}
	return ActorSnapshot{}, NotObserved
}

func pageLimit(limit int) int {
	if limit <= 0 {
		return 128
	}
	if limit > 256 {
		return 256
	}
	return limit
}

func scanLimit(limit int) int {
	if limit <= 0 || limit > 4096 {
		return 4096
	}
	return limit
}

// ReadEvents 的游标按记录序号推进，包括不匹配过滤器的记录，单次扫描最多 4096 条。
func (o *Observer) ReadEvents(q Query) EventPage {
	p := EventPage{NextCursor: q.Cursor, Availability: o.availability()}
	if o == nil || o.options.Mode < Diagnostics {
		p.Availability = Disabled
		return p
	}
	if !validQueryIdentity(q) {
		p.Availability = Unsupported
		return p
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	p.Coverage = o.coverageLocked()
	if o.length+o.errors.length == 0 {
		p.Availability = o.eventAvailability(q)
		return p
	}
	limit, budget := pageLimit(q.Limit), scanLimit(q.ScanLimit)
	liveOrdinary := sort.Search(o.length, func(i int) bool { return now.Sub(o.events[(o.head+i)%len(o.events)].retainedAt) <= o.options.TTL })
	liveFailure := sort.Search(o.errors.length, func(i int) bool {
		return now.Sub(o.errors.events[(o.errors.head+i)%len(o.errors.events)].retainedAt) <= o.options.TTL
	})
	if liveOrdinary == o.length && liveFailure == o.errors.length {
		p.Availability = Stale
		p.NextCursor = max(q.Cursor, o.sequence)
		return p
	}
	oldest := o.sequence
	if liveOrdinary < o.length {
		oldest = o.events[(o.head+liveOrdinary)%len(o.events)].event.Sequence
	}
	if liveFailure < o.errors.length {
		oldest = min(oldest, o.errors.events[(o.errors.head+liveFailure)%len(o.errors.events)].event.Sequence)
	}
	if q.Cursor != 0 && q.Cursor < oldest-1 {
		p.Availability = Evicted
	}
	ordinary := sort.Search(o.length, func(i int) bool { return o.events[(o.head+i)%len(o.events)].event.Sequence > q.Cursor })
	ordinary = max(ordinary, liveOrdinary)
	failure := sort.Search(o.errors.length, func(i int) bool {
		return o.errors.events[(o.errors.head+i)%len(o.errors.events)].event.Sequence > q.Cursor
	})
	failure = max(failure, liveFailure)
	for ordinary < o.length || failure < o.errors.length {
		var e Event
		if ordinary < o.length && (failure == o.errors.length || o.events[(o.head+ordinary)%len(o.events)].event.Sequence < o.errors.events[(o.errors.head+failure)%len(o.errors.events)].event.Sequence) {
			e = o.events[(o.head+ordinary)%len(o.events)].event
			ordinary++
		} else {
			e = o.errors.events[(o.errors.head+failure)%len(o.errors.events)].event
			failure++
		}
		if e.Sequence <= q.Cursor {
			continue
		}
		if p.Scanned >= budget || len(p.Events) >= limit {
			p.Truncated = true
			break
		}
		p.Scanned++
		p.NextCursor = e.Sequence
		if q.RequestID != "" && e.RequestID != q.RequestID || q.ActorID != "" && e.ActorID != q.ActorID || q.ActorPath != "" && e.ActorPath != q.ActorPath || q.TraceID != [16]byte{} && e.Context.TraceID != q.TraceID {
			continue
		}
		p.Events = append(p.Events, e)
	}
	if len(p.Events) == 0 && p.Availability == Available && !p.Truncated {
		p.Availability = o.eventAvailability(q)
	}
	return p
}

func (o *Observer) eventAvailability(q Query) Availability {
	if q.RequestID != "" {
		if r, ok := o.requests[q.RequestID]; ok && r.Availability == NotSampled {
			return NotSampled
		}
		if m, ok := o.missingRequests[q.RequestID]; ok {
			return m.state
		}
	}
	if o.length+o.errors.length == 0 && o.coverage.Expired > 0 {
		return Stale
	}
	return NotObserved
}

// FindRequests 按摘要最后记录的序号查询；二分定位后最多检查 ScanLimit 个有序索引项。
// 过滤器未命中也推进游标，调用方须在 Truncated 时继续读取，不能按空结果提前结束。
// 分页期间的更新会把摘要移到新序号，可能再次出现；Terminal 不被迟到事件覆盖。
func (o *Observer) FindRequests(q Query) RequestPage {
	p := RequestPage{NextCursor: q.Cursor, Availability: o.availability()}
	if o == nil || o.options.Mode < Diagnostics {
		p.Availability = Disabled
		return p
	}
	if !validQueryIdentity(q) {
		p.Availability = Unsupported
		return p
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	p.Coverage = o.coverageLocked()
	if q.RequestID != "" {
		if r, ok := o.requests[q.RequestID]; ok {
			p.Scanned = 1
			if now.Sub(r.UpdatedAt) > o.options.TTL {
				p.Availability = Stale
				return p
			}
			p.Requests = []RequestSnapshot{r}
			p.Availability = r.Availability
			p.NextCursor = r.LastSequence
			return p
		}
		if m, ok := o.missingRequests[q.RequestID]; ok {
			p.Availability = m.state
			return p
		}
		p.Availability = NotObserved
		return p
	}
	if q.Cursor != 0 && q.Cursor < o.requestEvictedThrough {
		p.Availability = Evicted
	}
	limit, budget := pageLimit(q.Limit), scanLimit(q.ScanLimit)
	index := sort.Search(len(o.requestIndex), func(i int) bool { return o.requestIndex[i].sequence > q.Cursor })
	expired := false
	for ; index < len(o.requestIndex); index++ {
		if p.Scanned == budget || len(p.Requests) == limit {
			p.Truncated = true
			break
		}
		entry := o.requestIndex[index]
		p.Scanned++
		p.NextCursor = entry.sequence
		r, ok := o.requests[entry.id]
		if !ok || r.LastSequence != entry.sequence {
			continue
		}
		if now.Sub(r.UpdatedAt) > o.options.TTL {
			expired = true
			continue
		}
		if q.ActorID != "" && r.ActorID != q.ActorID || q.ActorPath != "" && r.ActorPath != q.ActorPath || q.TraceID != [16]byte{} && r.Context.TraceID != q.TraceID {
			continue
		}
		p.Requests = append(p.Requests, r)
	}
	if len(p.Requests) == 0 && !p.Truncated && p.Availability == Available {
		p.Availability = NotObserved
		if expired {
			p.Availability = Stale
		}
	}
	return p
}

// WriteJSON 仅由调用方显式执行，编码的是脱离业务对象的值快照。
func (o *Observer) WriteJSON(w io.Writer) error { return json.NewEncoder(w).Encode(o.SnapshotSystem()) }
