package observability

import (
	"slices"
	"sort"
	"strings"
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

type pressureDirectoryEntry struct {
	key    pressureKey
	cursor string
}

// 目录只保存有界资源身份。首次查询排序，随后身份增删只移动有界目录项；
// 数值更新不重排目录，也不复制其它来源的 PressureSnapshot。目录仅移动指针，
// 节点数量受 MaxPressures 限制，删除时清空引用，不持有资源或业务对象。
func (o *Observer) pressureDirectoryLocked() []*pressureDirectoryEntry {
	if o.pressureDirectory == nil {
		o.pressureDirectory = make([]*pressureDirectoryEntry, 0, len(o.pressures))
		for key := range o.pressures {
			o.pressureDirectory = append(o.pressureDirectory, &pressureDirectoryEntry{key: key, cursor: string(key.component) + "\x00" + key.id})
		}
		slices.SortFunc(o.pressureDirectory, func(a, b *pressureDirectoryEntry) int { return strings.Compare(a.cursor, b.cursor) })
	}
	return o.pressureDirectory
}

func (o *Observer) pressureDirectoryIndex(key pressureKey) int {
	return sort.Search(len(o.pressureDirectory), func(i int) bool {
		entry := o.pressureDirectory[i].key
		if entry.component != key.component {
			return entry.component > key.component
		}
		return entry.id >= key.id
	})
}

func (o *Observer) insertPressureDirectoryLocked(key pressureKey) {
	if o.pressureDirectory == nil {
		return
	}
	index := o.pressureDirectoryIndex(key)
	entry := &pressureDirectoryEntry{key: key, cursor: string(key.component) + "\x00" + key.id}
	o.pressureDirectory = slices.Insert(o.pressureDirectory, index, entry)
}

func (o *Observer) removePressureDirectoryLocked(key pressureKey) {
	if o.pressureDirectory == nil {
		return
	}
	index := o.pressureDirectoryIndex(key)
	if index < len(o.pressureDirectory) && o.pressureDirectory[index].key == key {
		o.pressureDirectory = slices.Delete(o.pressureDirectory, index, index+1)
	}
}

// FindPressures 从有界目录二分定位，只复制本页实际扫描到的压力值。
// ScanLimit 包含未匹配过滤器的来源，数值和过期状态始终读取本次已发布值。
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
	defer o.mu.Unlock()
	rows := o.pressureDirectoryLocked()
	now := time.Now()
	p.Coverage = o.coverageLocked()
	index := sort.Search(len(rows), func(i int) bool { return rows[i].cursor > q.After })
	limit, budget := pageLimit(q.Limit), scanLimit(q.ScanLimit)
	p.Pressures = make([]PressureSnapshot, 0, min(limit, len(rows)-index))
	for ; index < len(rows); index++ {
		if p.Scanned >= budget || len(p.Pressures) >= limit {
			p.Truncated = true
			break
		}
		entry := rows[index]
		p.Scanned++
		p.NextCursor = entry.cursor
		if q.Component != "" && entry.key.component != q.Component {
			continue
		}
		row := o.pressures[entry.key]
		if row.Availability == Available && now.Sub(row.UpdatedAt) > o.options.TTL {
			row.Availability = Stale
		}
		p.Pressures = append(p.Pressures, row)
	}
	if len(p.Pressures) == 0 && !p.Truncated && p.Availability == Available {
		p.Availability = NotObserved
	}
	return p
}
