package observability

import (
	"container/list"
	"fmt"
	"testing"
	"time"
)

func TestMissingHistoryRefreshForgetAndNodeReuse(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics})
	table := make(map[string]missing)
	var order list.List
	now := time.Now()
	o.rememberMissing(table, &order, "a", Evicted, now, 2)
	o.rememberMissing(table, &order, "b", Stale, now, 2)
	a, b := table["a"].position, table["b"].position
	o.rememberMissing(table, &order, "a", Stale, now.Add(time.Second), 2)
	if len(table) != 2 || order.Len() != 2 || order.Back() != a || table["a"].state != Stale {
		t.Fatal("refresh created duplicate or failed to refresh recency")
	}
	o.rememberMissing(table, &order, "c", Evicted, now, 2)
	if _, ok := table["b"]; ok || table["c"].position != b {
		t.Fatal("missing history did not reuse the oldest node")
	}
	forgetMissing(table, &order, "a")
	forgetMissing(table, &order, "a")
	if len(table) != 1 || order.Len() != 1 {
		t.Fatal("forget leaked an order node")
	}
	for i := range 1000 {
		o.rememberMissing(table, &order, fmt.Sprint(i), Evicted, now, 2)
	}
	if len(table) != 2 || order.Len() != 2 {
		t.Fatal("history flood exceeded capacity")
	}
}

func TestRequestOldestSkipsUpdatesAndCompactionPreservesCurrentOrder(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxRequests: 3})
	for _, id := range []string{"a", "b", "c"} {
		o.Record(requestEvent(id))
	}
	for range 50 {
		o.Record(requestEvent("a"))
	}
	o.Record(requestEvent("d"))
	if o.FindRequests(Query{RequestID: "b"}).Availability != Evicted {
		t.Fatal("updated a was evicted before older b")
	}
	o.Record(requestEvent("c"))
	o.Record(requestEvent("e"))
	if o.FindRequests(Query{RequestID: "a"}).Availability != Evicted {
		t.Fatal("cursor after compaction skipped current oldest")
	}
	rows := o.FindRequests(Query{Limit: 256}).Requests
	if len(rows) != 3 || rows[0].RequestID != "d" || rows[1].RequestID != "c" || rows[2].RequestID != "e" {
		t.Fatalf("wrong retained order: %+v", rows)
	}
	if len(o.requestIndex) > 6 || o.requestOldest > len(o.requestIndex) {
		t.Fatal("request order cursor escaped bounded index")
	}
}

func TestActorOrderRefreshEvictsOldestAndRemovesStoppedIndex(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxActors: 2})
	o.UpdateActor(ActorSnapshot{InstanceID: "a", Lifecycle: "stopped"})
	o.UpdateActor(ActorSnapshot{InstanceID: "b", Lifecycle: "running"})
	o.UpdateActor(ActorSnapshot{InstanceID: "a", Lifecycle: "running"})
	if o.stoppedOrder.Len() != 0 || len(o.stoppedPositions) != 0 {
		t.Fatal("resumed lifecycle retained stopped index")
	}
	o.UpdateActor(ActorSnapshot{InstanceID: "c", Lifecycle: "stopped"})
	if _, status := o.InspectActor("b"); status != Evicted {
		t.Fatal("actor eviction did not respect latest update")
	}
	for i := range 1000 {
		o.UpdateActor(ActorSnapshot{InstanceID: fmt.Sprint(i), Lifecycle: "stopped"})
	}
	if len(o.actors) != 2 || len(o.actorPositions) != 2 || o.actorOrder.Len() != 2 || len(o.stoppedPositions) != 2 || o.stoppedOrder.Len() != 2 || len(o.missingActors) != 2 || o.missingActorOrder.Len() != 2 {
		t.Fatal("actor churn escaped bounded retention")
	}
}

func TestBulkExpiryWithFullMissingHistoryKeepsOnlyCurrentSummaries(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxRequests: 4, MaxActors: 4, TTL: time.Hour})
	for i := range 12 {
		id := fmt.Sprint(i)
		o.Record(requestEvent(id))
		o.UpdateActor(ActorSnapshot{InstanceID: id, Lifecycle: "stopped"})
	}
	o.mu.Lock()
	old := time.Now().Add(-2 * time.Hour)
	for id, row := range o.requests {
		row.UpdatedAt = old
		o.requests[id] = row
	}
	for id, row := range o.actors {
		row.UpdatedAt = old
		o.actors[id] = row
	}
	o.nextMapExpiry = time.Time{}
	o.expire(time.Now())
	o.mu.Unlock()
	if len(o.requests) != 0 || len(o.actors) != 0 || o.actorOrder.Len() != 0 || o.stoppedOrder.Len() != 0 {
		t.Fatal("bulk expiry left retained summaries or stale actor nodes")
	}
	for i := 8; i < 12; i++ {
		id := fmt.Sprint(i)
		if o.FindRequests(Query{RequestID: id}).Availability != Stale {
			t.Fatal("expired request lost bounded tombstone")
		}
		if _, status := o.InspectActor(id); status != Stale {
			t.Fatal("expired actor lost bounded tombstone")
		}
	}
	for i := range 12 {
		o.Record(requestEvent(fmt.Sprint(i)))
	}
	if len(o.requests) > 4 || len(o.missingRequests) > 4 || o.missingRequestOrder.Len() > 4 {
		t.Fatal("post-expiry reuse grew retention")
	}
}
