package observability

import (
	"fmt"
	"math"
	"testing"
	"time"
)

func requestEvent(id string) Event {
	return Event{RequestID: id, Kind: KindRequest, Phase: PhaseSend, Outcome: OutcomePending}
}

func TestFindRequestsPagesUseScanBudgetAndAdvanceEmptyMatches(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxRequests: 16})
	for i := range 12 {
		event := requestEvent(fmt.Sprint(i))
		if i == 11 {
			event.ActorID = "target"
		}
		o.Record(event)
	}
	var cursor uint64
	var found []RequestSnapshot
	for page := range 4 {
		p := o.FindRequests(Query{Cursor: cursor, ActorID: "target", ScanLimit: 3, Limit: 1})
		if p.Scanned > 3 || p.NextCursor <= cursor {
			t.Fatalf("budget or cursor failed: %+v", p)
		}
		if page < 3 && (len(p.Requests) != 0 || !p.Truncated || p.Availability != Available) {
			t.Fatalf("empty filtered page ended traversal: %+v", p)
		}
		found = append(found, p.Requests...)
		cursor = p.NextCursor
		if page == 3 && p.Truncated {
			t.Fatal("final exact-budget page falsely truncated")
		}
	}
	if len(found) != 1 || found[0].RequestID != "11" {
		t.Fatalf("filtered request lost: %+v", found)
	}
}

func TestFindRequestsDefaultBudgetSkipsObsoleteUpdates(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxEvents: 1})
	for i := range 4096 {
		o.Record(requestEvent(fmt.Sprint(i)))
	}
	for i := range 4096 {
		event := requestEvent(fmt.Sprint(i))
		event.Phase = PhaseComplete
		event.Terminal = true
		event.Outcome = OutcomeOK
		o.Record(event)
	}
	p := o.FindRequests(Query{})
	if p.Scanned != 4096 || len(p.Requests) != 0 || !p.Truncated || p.NextCursor != 4096 {
		t.Fatalf("obsolete index entries escaped budget: %+v", p)
	}
	next := o.FindRequests(Query{Cursor: p.NextCursor, Limit: 2})
	if next.Scanned != 2 || len(next.Requests) != 2 || next.Requests[0].RequestID != "0" || !next.Truncated {
		t.Fatalf("default budget could not continue: %+v", next)
	}
	if len(o.requestIndex) > 2*o.options.MaxRequests || cap(o.requestIndex) > 2*o.options.MaxRequests {
		t.Fatal("request index escaped its allocation cap")
	}
}

func TestFindRequestsUpdatesAcrossPagesAndCompactionKeepTerminal(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxRequests: 4})
	for _, id := range []string{"a", "b", "c", "d"} {
		o.Record(requestEvent(id))
	}
	first := o.FindRequests(Query{Limit: 1})
	if len(first.Requests) != 1 || first.Requests[0].RequestID != "a" {
		t.Fatalf("first row incorrect: %+v", first)
	}
	timeout := requestEvent("b")
	timeout.Phase = PhaseTimeout
	timeout.Outcome = OutcomeTimeout
	timeout.Terminal = true
	o.Record(timeout)
	for range 20 {
		late := requestEvent("b")
		late.Phase = PhaseReply
		late.Outcome = OutcomeOK
		o.Record(late)
	}
	var rows []RequestSnapshot
	cursor := first.NextCursor
	for range 12 {
		p := o.FindRequests(Query{Cursor: cursor, Limit: 1, ScanLimit: 1})
		if p.Scanned > 1 {
			t.Fatalf("scan limit failed: %+v", p)
		}
		rows = append(rows, p.Requests...)
		if !p.Truncated {
			break
		}
		if p.NextCursor <= cursor {
			t.Fatalf("compaction stalled cursor: %+v", p)
		}
		cursor = p.NextCursor
	}
	if len(rows) != 3 || rows[0].RequestID != "c" || rows[1].RequestID != "d" || rows[2].RequestID != "b" {
		t.Fatalf("updated order lost or duplicated requests: %+v", rows)
	}
	if !rows[2].Terminal || rows[2].Outcome != OutcomeTimeout || rows[2].Phase != PhaseTimeout {
		t.Fatalf("late update overwrote terminal: %+v", rows[2])
	}
	if len(o.requestIndex) > 8 || cap(o.requestIndex) > 8 {
		t.Fatal("repeated updates grew index")
	}
}

func TestFindRequestsEvictionAndExpiryRemainExplicit(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxRequests: 2, TTL: time.Hour})
	o.Record(requestEvent("a"))
	o.Record(requestEvent("b"))
	first := o.FindRequests(Query{Limit: 1})
	o.Record(requestEvent("a"))
	o.Record(requestEvent("c"))
	if p := o.FindRequests(Query{RequestID: "b"}); p.Availability != Evicted {
		t.Fatalf("evicted request reported absent: %+v", p)
	}
	p := o.FindRequests(Query{Cursor: first.NextCursor})
	if p.Availability != Evicted || len(p.Requests) != 2 || p.Requests[0].RequestID != "a" || p.Requests[1].RequestID != "c" {
		t.Fatalf("eviction did not preserve resumable order: %+v", p)
	}
	o.mu.Lock()
	for id, row := range o.requests {
		row.UpdatedAt = time.Now().Add(-2 * time.Hour)
		o.requests[id] = row
	}
	o.mu.Unlock()
	if p := o.FindRequests(Query{RequestID: "a"}); p.Availability != Stale {
		t.Fatalf("expired exact request returned: %+v", p)
	}
	if p := o.FindRequests(Query{}); p.Availability != Stale || len(p.Requests) != 0 || p.Scanned > 4096 {
		t.Fatalf("expired list returned live rows: %+v", p)
	}
}

func TestFindRequestsLastCursorAndConfigBoundaries(t *testing.T) {
	for _, options := range []Options{{Mode: Diagnostics, MaxActors: 4097}, {Mode: Diagnostics, MaxRequests: 4097}} {
		if _, err := New(options); err != ErrOptions {
			t.Fatalf("oversized query index allowed: %+v", options)
		}
	}
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxActors: 4096, MaxRequests: 4096})
	o.Record(requestEvent("one"))
	for _, budget := range []int{-1, 0, 4097} {
		p := o.FindRequests(Query{Cursor: math.MaxUint64, ScanLimit: budget})
		if p.Scanned != 0 || p.NextCursor != math.MaxUint64 || p.Truncated || len(p.Requests) != 0 {
			t.Fatalf("last cursor wrapped: %+v", p)
		}
	}
}

func TestSnapshotAndInspectDoNotSweepUnrelatedRetention(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, TTL: time.Hour})
	o.Record(requestEvent("expired"))
	o.UpdateActor(ActorSnapshot{InstanceID: "stopped", Path: "/stopped", Lifecycle: "stopped"})
	o.UpdateActor(ActorSnapshot{InstanceID: "live", Path: "/live", Lifecycle: "running"})
	o.mu.Lock()
	old := time.Now().Add(-2 * time.Hour)
	request := o.requests["expired"]
	request.UpdatedAt = old
	o.requests["expired"] = request
	actor := o.actors["stopped"]
	actor.UpdatedAt = old
	o.actors["stopped"] = actor
	o.events[o.head].retainedAt = old
	length := o.length
	o.mu.Unlock()
	snapshot := o.SnapshotSystem()
	if len(snapshot.Requests) != 0 || len(snapshot.Actors) != 1 || snapshot.Actors[0].InstanceID != "live" {
		t.Fatalf("expired rows included in snapshot: %+v", snapshot)
	}
	if _, status := o.InspectActor("live"); status != Available {
		t.Fatal("unrelated expiry changed live actor query")
	}
	if _, status := o.InspectActor("stopped"); status != Stale {
		t.Fatal("expired actor incorrectly available")
	}
	if p := o.ReadEvents(Query{}); p.Availability != Stale || p.Scanned != 0 || len(p.Events) != 0 {
		t.Fatalf("expired ring not skipped by index: %+v", p)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.length != length || len(o.requests) != 1 || len(o.actors) != 2 {
		t.Fatal("read query performed global retention cleanup")
	}
}
