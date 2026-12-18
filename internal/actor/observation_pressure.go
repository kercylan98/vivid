package actor

import (
	"strings"
	"time"

	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/observability"
)

func (a *actorObservation) initializePressureLocked() {
	if a.metricsOnly {
		return
	}
	now := time.Now()
	availability := observability.Unsupported
	if a.queueKnown {
		availability = observability.Available
	}
	a.snapshot.Mailbox = observability.MailboxPressure{Availability: availability, UpdatedAt: now,
		User:         observability.QueuePressure{Availability: availability, UpdatedAt: now, Capacity: int64(a.owner.options.MailboxCapacity), CapacityKnown: a.queueKnown && a.owner.options.MailboxCapacity > 0},
		System:       observability.QueuePressure{Availability: availability, UpdatedAt: now},
		Continuation: observability.QueuePressure{Availability: availability, UpdatedAt: now}}
	a.updateAsyncPressureLocked()
	if a.snapshot.Scheduler.Availability == "" {
		a.snapshot.Scheduler = observability.SchedulerPressure{Availability: observability.Available, UpdatedAt: now, DueKnown: true}
	}
}

// QueueChanged 与队列接纳/取出同一次执行，不访问邮箱缓冲或Actor当前消息。
func (a *actorObservation) QueueChanged(class mailbox.QueueClass, delta int64) {
	if a.metricsOnly {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p := &a.snapshot.Mailbox
	q := &p.User
	if class == mailbox.QueueSystem {
		q = &p.System
	} else if class == mailbox.QueueContinuation {
		q = &p.Continuation
	}
	q.Pending += delta
	now := time.Now()
	q.UpdatedAt, p.UpdatedAt = now, now
	q.Availability, p.Availability = observability.Available, observability.Available
	// 未为空时不推算最老项，也不为不受限邮箱新增无界时间戳队列。
	q.OldestKnown = q.Pending == 0
	a.publishLocked()
}

func (a *actorObservation) QueuePaused(paused, asyncWait bool) {
	if a.metricsOnly {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p := &a.snapshot.Mailbox
	p.Paused, p.PauseReasons, p.PauseSourceKnown = paused, 0, !paused
	if paused {
		p.PauseReasons |= observability.PauseMailbox
	}
	if asyncWait {
		p.PauseReasons |= observability.PauseAsyncWait
	}
	p.UpdatedAt = time.Now()
	a.publishLocked()
}

func (a *actorObservation) updateAsyncPressureLocked() {
	if a.metricsOnly {
		return
	}
	capacity := a.owner.options.AsyncCapacity
	if capacity == 0 {
		capacity = 64
	}
	p := a.snapshot.Async
	initial := p.UpdatedAt.IsZero()
	p.Availability, p.UpdatedAt, p.Pending, p.Capacity = observability.Available, time.Now(), int64(a.snapshot.AsyncPending), int64(capacity)
	if initial {
		p.RunningKnown, p.ReadyKnown = true, true
	}
	a.snapshot.Async = p
}

func (a *actorObservation) rememberPressureError(trace observability.TraceContext, requestID, messageID string, kind observability.Kind, phase observability.Phase, outcome observability.Outcome, reason observability.Reason) {
	if a.metricsOnly || outcome == observability.OutcomeOK || outcome == observability.OutcomePending || outcome == observability.OutcomeLate || outcome == observability.OutcomeUnhandled {
		return
	}
	if len(requestID) > observability.MaxIdentityBytes {
		requestID = ""
	} else {
		requestID = strings.Clone(requestID)
	}
	if len(messageID) > observability.MaxIdentityBytes {
		messageID = ""
	} else {
		messageID = strings.Clone(messageID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	copy(a.snapshot.RecentErrors[1:], a.snapshot.RecentErrors[:len(a.snapshot.RecentErrors)-1])
	a.snapshot.RecentErrors[0] = observability.ErrorFact{At: time.Now(), Kind: kind, Phase: phase, Outcome: outcome, Reason: reason, Context: trace, RequestID: requestID, MessageID: messageID}
	if int(a.snapshot.ErrorCount) < len(a.snapshot.RecentErrors) {
		a.snapshot.ErrorCount++
	}
	a.publishLocked()
}
