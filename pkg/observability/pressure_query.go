package observability

import (
	"sort"
	"time"
)

type PressureQuery struct {
	Component PressureComponent
	After     string // 不透明游标，原样使用上一页的 NextCursor
	Limit     int
	ScanLimit int
}
type PressurePage struct {
	Pressures    []PressureSnapshot `json:"pressures"`
	NextCursor   string             `json:"nextCursor"`
	Scanned      int                `json:"scanned"`
	Truncated    bool               `json:"truncated"`
	Availability Availability       `json:"availability"`
	Coverage     Coverage           `json:"coverage"`
}

func pressureCursor(row PressureSnapshot) string {
	return string(row.Component) + "\x00" + row.InstanceID
}

// FindPressures 先复制最多 4096 份已发布值再排序；ScanLimit 只限制随后的过滤扫描。
// 不调用组件或邮箱，分页不是固定业务快照。
func (o *Observer) FindPressures(q PressureQuery) PressurePage {
	p := PressurePage{NextCursor: q.After, Availability: o.availability()}
	if o == nil || o.Mode() == Off {
		p.Availability = Disabled
		return p
	}
	if len(q.After) > MaxIdentityBytes+64 || q.Component != "" && !validPressureComponent(q.Component) {
		p.Availability = Unsupported
		return p
	}
	o.mu.Lock()
	rows := o.pressureSnapshotsLocked(time.Now())
	p.Coverage = o.coverageLocked()
	o.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool { return pressureCursor(rows[i]) < pressureCursor(rows[j]) })
	index := sort.Search(len(rows), func(i int) bool { return pressureCursor(rows[i]) > q.After })
	limit, budget := pageLimit(q.Limit), scanLimit(q.ScanLimit)
	for ; index < len(rows); index++ {
		if p.Scanned >= budget || len(p.Pressures) >= limit {
			p.Truncated = true
			break
		}
		row := rows[index]
		p.Scanned++
		p.NextCursor = pressureCursor(row)
		if q.Component != "" && row.Component != q.Component {
			continue
		}
		p.Pressures = append(p.Pressures, row)
	}
	if len(p.Pressures) == 0 && !p.Truncated && p.Availability == Available {
		p.Availability = NotObserved
	}
	return p
}
