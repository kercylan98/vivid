package observability

// requestIndexEntry 按真实记录序号追加，更新后旧位置失效，不复制摘要或业务对象。
type requestIndexEntry struct {
	sequence uint64
	id       string
}

// appendRequestIndex 将索引限制为摘要额度的两倍；整理只发生于记录端。
// 查询可按序号二分定位，分页不会因 map 遍历顺序变化遗漏仍保留的摘要。
func (o *Observer) appendRequestIndex(s RequestSnapshot) {
	if len(o.requestIndex) == 2*o.options.MaxRequests {
		used := 0
		for _, entry := range o.requestIndex {
			if current, ok := o.requests[entry.id]; ok && current.LastSequence == entry.sequence {
				o.requestIndex[used] = entry
				used++
			}
		}
		clear(o.requestIndex[used:])
		o.requestIndex = o.requestIndex[:used]
		o.requestOldest = 0
	}
	o.requestIndex = append(o.requestIndex, requestIndexEntry{sequence: s.LastSequence, id: s.RequestID})
}

// oldestRequest 只跳过已经失效的前缀；每个索引项最多跳过一次，更新和淘汰不会全表找最小序号。
func (o *Observer) oldestRequest() (string, RequestSnapshot, bool) {
	for o.requestOldest < len(o.requestIndex) {
		entry := o.requestIndex[o.requestOldest]
		if current, exists := o.requests[entry.id]; exists && current.LastSequence == entry.sequence {
			return entry.id, current, true
		}
		o.requestOldest++
	}
	return "", RequestSnapshot{}, false
}
