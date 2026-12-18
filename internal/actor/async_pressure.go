package actor

import (
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

// 调用方已持actorAsync.mu；每个epoch只发布自身差量，Context快照汇总未释放的全部epoch。
// Capacity仍是原有的单epoch准入额度，不修改重启后新epoch的业务准入规则。
func (a *actorAsync) publishPressureLocked() {
	o := a.owner.observation
	if o == nil || o.metricsOnly {
		return
	}
	capacity := a.owner.options.AsyncCapacity
	if capacity == 0 {
		capacity = 64
	}
	runningDelta := a.pressureRunning - a.pressurePublishedRunning
	readyDelta := a.pressureReady - a.pressurePublishedReady
	a.pressurePublishedRunning, a.pressurePublishedReady = a.pressureRunning, a.pressureReady
	o.mu.Lock()
	p := o.snapshot.Async
	p.Availability, p.UpdatedAt = observability.Available, time.Now()
	p.Pending, p.Capacity = int64(o.snapshot.AsyncPending), int64(capacity)
	p.Running += runningDelta
	p.Ready += readyDelta
	p.RunningKnown, p.ReadyKnown = true, true
	o.snapshot.Async = p
	o.publishLocked()
	o.mu.Unlock()
}
