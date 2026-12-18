package observability

import (
	"strings"
	"testing"
	"time"
)

func TestPressureBoundedIndexCopiesAndReportsUnknown(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics, MaxPressures: 2, MaxStringBytes: 1, TTL: time.Second})
	put := func(id string) {
		o.UpdatePressure(PressureSnapshot{Component: PressureRemotingOutbound, InstanceID: id, PendingItems: 2, ItemsKnown: true, EncodedItems: 1, EncodedBytes: 32, EncodedKnown: true})
	}
	put("first")
	put("second")
	put("first")
	put("third")
	s := o.SnapshotSystem()
	if len(s.Pressures) != 2 || s.Pressures[0].InstanceID != "first" || s.Pressures[1].InstanceID != "third" || s.Coverage.PressureEvicted != 1 {
		t.Fatalf("bound/order/identity: %+v", s)
	}
	if s.Pressures[0].BytesKnown || s.Pressures[0].CapacityBytesKnown || s.Pressures[0].OldestKnown {
		t.Fatal("invented pressure knowledge")
	}
	s.Pressures[0].PendingItems = 99
	if o.SnapshotSystem().Pressures[0].PendingItems != 2 {
		t.Fatal("shared mutable pressure")
	}
	o.RemovePressure(PressureRemotingOutbound, "first")
	if len(o.SnapshotSystem().Pressures) != 1 {
		t.Fatal("remove failed")
	}
	o.UpdatePressure(PressureSnapshot{Component: PressureStoreQueue, InstanceID: "old", UpdatedAt: time.Now().Add(-2 * time.Second)})
	for _, row := range o.SnapshotSystem().Pressures {
		if row.InstanceID == "old" && row.Availability != Stale {
			t.Fatal("old pressure shown available")
		}
	}
	for _, row := range []PressureSnapshot{
		{Component: "business-id", InstanceID: "x"},
		{Component: PressureStoreQueue, InstanceID: strings.Repeat("x", MaxIdentityBytes+1)},
		{Component: PressureStoreQueue, InstanceID: "x", PendingItems: -1},
		{Component: PressureStoreQueue, InstanceID: "x", ItemsKnown: true, EncodedKnown: true, EncodedItems: 1},
	} {
		o.UpdatePressure(row)
	}
	if o.SnapshotSystem().Coverage.PressureDropped != 4 {
		t.Fatal("invalid pressure not counted")
	}
}

func TestPressurePaginationFilteringMakesProgress(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics})
	for _, id := range []string{"one", "two", "three"} {
		o.UpdatePressure(PressureSnapshot{Component: PressureDeliveryConsumer, InstanceID: id})
	}
	o.UpdatePressure(PressureSnapshot{Component: PressureStoreQueue, InstanceID: "store"})
	page := o.FindPressures(PressureQuery{Component: PressureStoreQueue, ScanLimit: 1})
	if len(page.Pressures) != 0 || !page.Truncated || page.Scanned != 1 || page.NextCursor == "" {
		t.Fatalf("empty filtered page did not progress: %+v", page)
	}
	for page.Truncated {
		page = o.FindPressures(PressureQuery{Component: PressureStoreQueue, After: page.NextCursor, ScanLimit: 1})
	}
	if len(page.Pressures) != 1 || page.Pressures[0].InstanceID != "store" {
		t.Fatalf("lost filtered source: %+v", page)
	}
	if o.FindPressures(PressureQuery{After: strings.Repeat("x", MaxIdentityBytes+65)}).Availability != Unsupported {
		t.Fatal("oversized pressure cursor accepted")
	}
}

func TestDisplayTruncationCountsWithoutChangingIdentity(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxStringBytes: 1})
	o.Record(Event{ActorID: "identity-intact", MessageType: "long-type", Kind: KindMessage, Phase: PhaseSend})
	p := o.ReadEvents(Query{})
	if len(p.Events) != 1 || p.Events[0].ActorID != "identity-intact" || p.Coverage.TruncatedStrings != 1 {
		t.Fatalf("display truncation coverage: %+v", p)
	}
}

func TestActorPressureFreshnessUsesEachPublishedBoundary(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, TTL: time.Second})
	now := time.Now()
	old := now.Add(-2 * time.Second)
	actor := ActorSnapshot{InstanceID: "one", Lifecycle: "running", UpdatedAt: now, Mailbox: MailboxPressure{Availability: Available, UpdatedAt: now, User: QueuePressure{Availability: Available, UpdatedAt: old}, System: QueuePressure{Availability: Available, UpdatedAt: now}}, Async: AsyncPressure{Availability: Available, UpdatedAt: old}, Scheduler: SchedulerPressure{Availability: Available}}
	o.UpdateActor(actor)
	row := o.SnapshotSystem().Actors[0]
	if row.Mailbox.User.Availability != Stale || row.Mailbox.System.Availability != Available || row.Async.Availability != Stale || row.Scheduler.Availability != NotObserved {
		t.Fatalf("freshness lost: %+v", row)
	}
	if o.actors["one"].Mailbox.User.Availability != Available {
		t.Fatal("query changed stored snapshot")
	}
}

func TestEventLinksAndAttemptIdentityRemainBoundedValues(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxStringBytes: 1})
	link := o.NewContext(TraceContext{})
	e := Event{Context: o.NewContext(TraceContext{}), Kind: KindDelivery, Phase: PhaseSend, AttemptID: "stable-message/attempt-2", LinkCount: 1}
	e.Links[0] = link
	o.Record(e)
	e.Links[0] = TraceContext{}
	page := o.ReadEvents(Query{})
	if len(page.Events) != 1 || page.Events[0].Links[0] != link || page.Events[0].AttemptID != "stable-message/attempt-2" {
		t.Fatal("link/identity changed")
	}
	invalid := page.Events[0]
	invalid.LinkCount = MaxEventLinks + 1
	o.Record(invalid)
	invalid = page.Events[0]
	invalid.Links[0] = TraceContext{}
	o.Record(invalid)
	invalid = page.Events[0]
	invalid.AttemptID = strings.Repeat("x", MaxIdentityBytes+1)
	o.Record(invalid)
	if o.SnapshotSystem().Coverage.Dropped != 3 {
		t.Fatal("invalid links/attempt accepted")
	}
}
