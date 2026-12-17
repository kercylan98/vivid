package actor

import (
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/internal/virtual"
)

type virtualDrain struct {
	done     chan struct{}
	err      error // 只保留首个失败，避免按实例数累计错误
	finished bool
}

func (s *System) drainVirtualActors(timeout ...time.Duration) error {
	began := time.Now()
	budget := s.options.StopTimeout
	if len(timeout) > 0 {
		budget = timeout[0]
	}
	var drains []*virtualDrain
	for _, v := range s.virtualCoordinators() {
		drain, err := v.beginDrain()
		if err != nil {
			return err
		}
		drains = append(drains, drain)
	}
	var expired <-chan time.Time
	if budget > 0 {
		timer := time.NewTimer(max(time.Nanosecond, time.Until(began.Add(budget))))
		defer timer.Stop()
		expired = timer.C
	}
	var result error
	for _, drain := range drains {
		select {
		case <-drain.done:
			result = errors.Join(result, drain.err)
		case <-expired:
			return errors.Join(result, context.DeadlineExceeded)
		}
	}
	return result
}

func (v *virtualCoordinator) beginDrain() (*virtualDrain, error) {
	s := v.system
	v.mu.Lock()
	s.statusLock.Lock()
	state := s.status
	s.statusLock.Unlock()
	if state != start || v.closed {
		v.mu.Unlock()
		if state == ready || state == starting {
			return nil, vivid.ErrorActorSystemNotStarted
		}
		return nil, vivid.ErrorActorSystemStopped
	}
	var rejected []virtualRouteDelivery
	if v.drain == nil {
		v.drain = &virtualDrain{done: make(chan struct{})}
		for key, entry := range v.entries {
			rejected = append(rejected, entry.activating...)
			v.pending -= len(entry.activating)
			entry.activating = nil
			if entry.mailbox != nil && !entry.mailbox.closing {
				if entry.creating {
					// 创建完成时先投递此前接纳的本地队列，再放入普通终止消息。
					entry.mailbox.closing = true
				} else {
					entry.mailbox.drainLocked()
				}
			}
			if !entry.creating && entry.mailbox == nil && (entry.ownership == nil || entry.ownership.recovering) && len(entry.queue) == 0 {
				if entry.ownership != nil && entry.ownership.recovering {
					v.failDrainLocked(clusterstore.ErrRaftOutcomeUnknown)
				}
				delete(v.entries, key)
			}
		}
		waiting := v.waiting[:0]
		for _, entry := range v.waiting {
			if v.entries[entry.key] == entry {
				waiting = append(waiting, entry)
			}
		}
		clear(v.waiting[len(waiting):])
		v.waiting = waiting
	}
	drain := v.drain
	v.mu.Unlock()
	for _, delivery := range rejected {
		v.replyActivation(delivery, virtual.ActivationUnavailable, 0)
	}
	v.finishDrain()

	return drain, nil
}

// drainLocked 与所有业务入队共用准入锁；终止消息排在已接纳的普通队列之后。
// 暂停的邮箱仍等待恢复，暂存区和用户异步工作不属于此队列。
func (m *virtualMailbox) drainLocked() {
	m.closing = true
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.check = nil
	m.coordinator.system.markActorAsClosing(m.ctx.ref)
	m.enqueueLocked(mailbox.NewEnvelop(false, m.coordinator.system.ref, m.ctx.ref,
		&vivid.OnKill{Killer: m.coordinator.system.ref, Poison: true, Reason: "virtual actor hosting drain"}))
}

func (v *virtualCoordinator) failDrainLocked(err error) {
	if err != nil && v.drain != nil && !v.drain.finished && v.drain.err == nil {
		v.drain.err = publicVirtualRouteError(0, err)
	}
}

func (v *virtualCoordinator) finishDrain() {
	v.mu.Lock()
	v.finishDrainLocked()
	v.mu.Unlock()
}

func (v *virtualCoordinator) finishDrainLocked() {
	if v.drain != nil && !v.drain.finished && v.running == 0 && len(v.entries) == 0 {
		v.drain.finished = true
		close(v.drain.done)
	}
}
