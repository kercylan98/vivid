package actor

import (
	"container/heap"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

// 索引只覆盖已登记的真实任务；不为查询扫描全部定时器，也不持有额外业务负载。
type schedulerPressureHeap []*scheduledTask

func (h schedulerPressureHeap) Len() int           { return len(h) }
func (h schedulerPressureHeap) Less(i, j int) bool { return h[i].due.Before(h[j].due) }
func (h schedulerPressureHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].pressureIndex = i
	h[j].pressureIndex = j
}
func (h *schedulerPressureHeap) Push(v any) {
	t := v.(*scheduledTask)
	t.pressureIndex = len(*h)
	*h = append(*h, t)
}
func (h *schedulerPressureHeap) Pop() any {
	old := *h
	t := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	t.pressureIndex = -1
	return t
}

// 调用方持有Scheduler.mu；此方向只发布值，不从Actor快照反向取得调度锁。
func (s *Scheduler) pressureTaskChanged(task *scheduledTask) {
	a := s.ctx.observation
	if a == nil || a.metricsOnly {
		return
	}
	registered := s.tasks[task.reference] == task && !task.due.IsZero()
	if task.pressureIndex >= 0 {
		if registered {
			heap.Fix(&s.pressure, task.pressureIndex)
		} else {
			heap.Remove(&s.pressure, task.pressureIndex)
		}
	} else if registered {
		heap.Push(&s.pressure, task)
	}
	p := observability.SchedulerPressure{Availability: observability.Available, UpdatedAt: time.Now(), Tasks: int64(len(s.tasks)), DueKnown: len(s.pressure) == len(s.tasks)}
	if len(s.pressure) > 0 {
		p.EarliestDue = s.pressure[0].due
	}
	a.mu.Lock()
	a.snapshot.Scheduler = p
	a.publishLocked()
	a.mu.Unlock()
}
