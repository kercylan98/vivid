package observability

import (
	"hash/maphash"
	"strings"
)

// 只缓存已经复制的有界字符串，不能让短切片保留调用方的大块存储。
// 直接映射缓存始终只有 512 个槽；碰撞只替换缓存，不影响已经发布的值。
// 所有访问由 Observer.mu 保护，不添加消息级锁或全局字符串登记。
const retainedTextSlots = 512

type retainedTextCache struct {
	seed  maphash.Seed
	slots [retainedTextSlots]string
}

func (o *Observer) retainTextLocked(s string) string {
	if s == "" {
		return ""
	}
	c := o.retainedText
	slot := &c.slots[maphash.String(c.seed, s)%retainedTextSlots]
	if *slot == s {
		return *slot
	}
	*slot = strings.Clone(s)
	return *slot
}

func (o *Observer) textLocked(s string) string {
	return o.retainTextLocked(o.limitText(s))
}
