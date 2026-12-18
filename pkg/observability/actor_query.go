package observability

import (
	"sort"
	"time"
)

// ActorQuery.After 是上一页的实例身份，不是可复用的 Actor 路径。
// 每次查询扫描最多 4096 个已保留实例，分页期间的新增、淘汰和状态更新仍可见。
type ActorQuery struct {
	After string
	Limit int
}

type ActorInspection struct {
	Actor        ActorSnapshot `json:"actor"`
	Availability Availability  `json:"availability"`
}

type ActorPage struct {
	Actors       []ActorInspection `json:"actors"`
	NextCursor   string            `json:"nextCursor"`
	Scanned      int               `json:"scanned"`
	Truncated    bool              `json:"truncated"`
	Availability Availability      `json:"availability"`
	Coverage     Coverage          `json:"coverage"`
}

// FindActors 只复制本页的值快照，查询不调用目标 Actor 或邮箱。
func (o *Observer) FindActors(q ActorQuery) ActorPage {
	p := ActorPage{Availability: o.availability()}
	if o == nil || o.options.Mode < Diagnostics {
		p.Availability = Disabled
		return p
	}
	if len(q.After) > MaxIdentityBytes {
		p.Availability = Unsupported
		return p
	}
	p.NextCursor = q.After
	limit := q.Limit
	if limit <= 0 {
		limit = 64
	}
	if limit > 256 {
		limit = 256
	}
	now := time.Now()
	o.mu.Lock()
	defer o.mu.Unlock()
	p.Coverage = o.coverageLocked()
	ids := make([]string, 0, len(o.actors))
	for id, actor := range o.actors {
		p.Scanned++
		if (actor.Lifecycle == "stopped" || actor.Lifecycle == "killed") && now.Sub(actor.UpdatedAt) > o.options.TTL {
			continue
		}
		if id > q.After {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	p.Truncated = len(ids) > limit
	if len(ids) > limit {
		ids = ids[:limit]
	}
	p.Actors = make([]ActorInspection, 0, len(ids))
	for _, id := range ids {
		a := o.actors[id]
		state := Available
		if now.Sub(a.UpdatedAt) > o.options.TTL {
			state = Stale
		}
		p.Actors = append(p.Actors, ActorInspection{Actor: o.actorSnapshotAt(a, now), Availability: state})
		p.NextCursor = id
	}
	return p
}
