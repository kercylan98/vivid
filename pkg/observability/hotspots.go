package observability

import (
	"sort"
	"time"
)

type HotspotBy string

const (
	HotspotPending    HotspotBy = "pending"
	HotspotProcessing HotspotBy = "processing"
	HotspotAsync      HotspotBy = "async"
)

type HotspotQuery struct {
	By    HotspotBy
	Limit int
}

type ActorHotspot struct {
	Actor        ActorSnapshot `json:"actor"`
	Score        int64         `json:"score"` // processing 使用纳秒，其余为当前占用数
	Availability Availability  `json:"availability"`
}

type HotspotPage struct {
	Actors       []ActorHotspot `json:"actors"`
	By           HotspotBy      `json:"by"`
	Scanned      int            `json:"scanned"`
	Unknown      int            `json:"unknown"`
	Truncated    bool           `json:"truncated"`
	Availability Availability   `json:"availability"`
	Coverage     Coverage       `json:"coverage"`
}

// TopActors 只扫描已经发布的最多 4096 份值快照，结果最多 100 条。
// 截断表示保留集合也未扫描完整，不能据此宣称全系统最热 Actor。
func (o *Observer) TopActors(q HotspotQuery) HotspotPage {
	if q.By == "" {
		q.By = HotspotPending
	}
	p := HotspotPage{By: q.By, Availability: o.availability()}
	if o == nil || o.options.Mode < Diagnostics {
		p.Availability = Disabled
		return p
	}
	if q.By != HotspotPending && q.By != HotspotProcessing && q.By != HotspotAsync {
		p.Availability = Unsupported
		return p
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}
	now := time.Now()
	o.mu.Lock()
	p.Coverage = o.coverageLocked()
	actors := make([]ActorSnapshot, 0, len(o.actors))
	for _, actor := range o.actors {
		actors = append(actors, actor)
	}
	o.mu.Unlock()
	for _, actor := range actors {
		if p.Scanned == 4096 {
			p.Truncated = true
			break
		}
		p.Scanned++
		if actor.Lifecycle == "stopped" || actor.Lifecycle == "killed" {
			continue
		}
		row := ActorHotspot{Actor: o.actorSnapshotAt(actor, now), Availability: Available}
		if now.Sub(actor.UpdatedAt) > o.options.TTL {
			row.Availability = Stale
		}
		switch q.By {
		case HotspotPending:
			if !actor.DepthKnown {
				p.Unknown++
				continue
			}
			row.Score = actor.Pending
		case HotspotAsync:
			row.Score = int64(actor.AsyncPending)
		case HotspotProcessing:
			if !actor.ProcessingSince.IsZero() {
				row.Score = int64(now.Sub(actor.ProcessingSince))
				if row.Score < 0 {
					row.Score = 0
				}
			}
		}
		index := sort.Search(len(p.Actors), func(i int) bool {
			return p.Actors[i].Score < row.Score || p.Actors[i].Score == row.Score && p.Actors[i].Actor.InstanceID > row.Actor.InstanceID
		})
		if index >= limit {
			continue
		}
		p.Actors = append(p.Actors, ActorHotspot{})
		copy(p.Actors[index+1:], p.Actors[index:])
		p.Actors[index] = row
		if len(p.Actors) > limit {
			p.Actors = p.Actors[:limit]
		}
	}
	return p
}
