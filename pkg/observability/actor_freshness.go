package observability

import "time"

// actorSnapshotAt 只规范返回副本；Actor 未发布进展时，子维度不能冒充新鲜事实。
func (o *Observer) actorSnapshotAt(actor ActorSnapshot, now time.Time) ActorSnapshot {
	actorStale := actor.UpdatedAt.IsZero() || now.Sub(actor.UpdatedAt) > o.options.TTL
	fresh := func(state Availability, updated time.Time) Availability {
		if state != Available {
			return state
		}
		if updated.IsZero() {
			return NotObserved
		}
		if actorStale || now.Sub(updated) > o.options.TTL {
			return Stale
		}
		return state
	}
	actor.Mailbox.Availability = fresh(actor.Mailbox.Availability, actor.Mailbox.UpdatedAt)
	actor.Mailbox.User.Availability = fresh(actor.Mailbox.User.Availability, actor.Mailbox.User.UpdatedAt)
	actor.Mailbox.System.Availability = fresh(actor.Mailbox.System.Availability, actor.Mailbox.System.UpdatedAt)
	actor.Mailbox.Continuation.Availability = fresh(actor.Mailbox.Continuation.Availability, actor.Mailbox.Continuation.UpdatedAt)
	actor.Async.Availability = fresh(actor.Async.Availability, actor.Async.UpdatedAt)
	actor.Scheduler.Availability = fresh(actor.Scheduler.Availability, actor.Scheduler.UpdatedAt)
	actor.Router.Availability = fresh(actor.Router.Availability, actor.Router.UpdatedAt)
	return actor
}
