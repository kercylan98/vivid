package observability

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSmallDisplayLimitKeepsFullActorRequestAndMessageIdentities(t *testing.T) {
	for _, limit := range []int{0, 1, 16, 128} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			systemID := strings.Repeat("s", 128)
			o := newTestObserver(t, Options{Mode: Diagnostics, SystemID: systemID, MaxStringBytes: limit})
			for _, suffix := range []string{"1", "2"} {
				actorID := systemID + "/" + suffix
				path := "/actors/" + systemID + "/" + suffix
				requestID := systemID + "/request/" + suffix
				messageID := systemID + "/message/" + suffix
				o.UpdateActor(ActorSnapshot{InstanceID: actorID, Path: path, Lifecycle: "running", Type: strings.Repeat("t", 160), CurrentRequestID: requestID})
				o.Record(Event{Kind: KindRequest, Phase: PhaseSend, Outcome: OutcomePending, ActorID: actorID, ActorPath: path, RequestID: requestID, MessageID: messageID})
			}
			if s := o.SnapshotSystem(); len(s.Actors) != 2 || len(s.Requests) != 2 {
				t.Fatalf("identities merged under display limit %d: %+v", limit, s)
			}
			for _, suffix := range []string{"1", "2"} {
				actorID := systemID + "/" + suffix
				path := "/actors/" + systemID + "/" + suffix
				requestID := systemID + "/request/" + suffix
				messageID := systemID + "/message/" + suffix
				for _, lookup := range []string{actorID, path} {
					actor, status := o.InspectActor(lookup)
					if status != Available || actor.InstanceID != actorID || actor.Path != path || actor.CurrentRequestID != requestID {
						t.Fatalf("full identity query failed: %+v %s", actor, status)
					}
					if len(actor.Type) != min(160, o.options.MaxStringBytes) {
						t.Fatal("display text bypassed configured bound")
					}
				}
				requests := o.FindRequests(Query{RequestID: requestID})
				if len(requests.Requests) != 1 || requests.Requests[0].ActorID != actorID {
					t.Fatalf("request identity merged: %+v", requests)
				}
				for _, query := range []Query{{RequestID: requestID}, {ActorID: actorID}, {ActorPath: path}} {
					page := o.ReadEvents(query)
					if len(page.Events) != 1 || page.Events[0].RequestID != requestID || page.Events[0].MessageID != messageID {
						t.Fatalf("identity filter mismatched: %+v", page)
					}
				}
			}
		})
	}
}

func TestSmallDisplayLimitKeepsTraceDerivedRequestsSeparate(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxStringBytes: 1})
	root := o.NewContext(TraceContext{})
	one, two := o.NewContext(root), o.NewContext(root)
	o.Record(Event{Kind: KindRequest, Phase: PhaseTimeout, Outcome: OutcomeTimeout, Terminal: true, Context: one})
	o.Record(Event{Kind: KindRequest, Phase: PhaseComplete, Outcome: OutcomeOK, Terminal: true, Context: two})
	o.Record(Event{Kind: KindRequest, Phase: PhaseReply, Outcome: OutcomeOK, Context: one})
	first, second := o.FindRequests(Query{RequestID: one.SpanString()}), o.FindRequests(Query{RequestID: two.SpanString()})
	if len(first.Requests) != 1 || first.Requests[0].Outcome != OutcomeTimeout || len(second.Requests) != 1 || second.Requests[0].Outcome != OutcomeOK {
		t.Fatalf("trace-derived requests merged or terminal changed: %+v %+v", first, second)
	}
	if len(o.FindRequests(Query{}).Requests) != 2 {
		t.Fatal("same-trace sibling requests collapsed")
	}
}

func TestIdentityBoundRejectsWholeObservationWithoutPrefixAliasing(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxStringBytes: 1})
	accepted := strings.Repeat("i", MaxIdentityBytes)
	tooLong := accepted + "x"
	o.UpdateActor(ActorSnapshot{InstanceID: accepted, Path: "/accepted", Lifecycle: "running"})
	o.Record(requestEvent(accepted))
	for _, event := range []Event{
		{Kind: KindRequest, RequestID: tooLong},
		{Kind: KindRequest, RequestID: accepted, MessageID: tooLong, Phase: PhaseComplete, Terminal: true},
		{Kind: KindRequest, RequestID: accepted, ActorID: tooLong, Phase: PhaseComplete, Terminal: true},
		{Kind: KindRequest, RequestID: accepted, ActorPath: tooLong, Phase: PhaseComplete, Terminal: true},
	} {
		o.Record(event)
	}
	for _, actor := range []ActorSnapshot{
		{InstanceID: tooLong, Path: "/different"},
		{InstanceID: accepted, Path: tooLong},
		{InstanceID: accepted, Path: "/different", CurrentRequestID: tooLong},
	} {
		o.UpdateActor(actor)
	}
	if actor, status := o.InspectActor(accepted); status != Available || actor.Path != "/accepted" {
		t.Fatalf("invalid identity overwrote a valid actor: %+v %s", actor, status)
	}
	if _, status := o.InspectActor(tooLong); status != Unsupported {
		t.Fatal("oversized actor query aliased a valid prefix")
	}
	for _, query := range []Query{{RequestID: tooLong}, {ActorID: tooLong}, {ActorPath: tooLong}} {
		if o.ReadEvents(query).Availability != Unsupported || o.FindRequests(query).Availability != Unsupported {
			t.Fatal("oversized identity query was truncated")
		}
	}
	if request := o.FindRequests(Query{RequestID: accepted}).Requests; len(request) != 1 || request[0].Terminal || request[0].Phase != PhaseSend {
		t.Fatalf("invalid observation mutated accepted request: %+v", request)
	}
	s := o.SnapshotSystem()
	if len(s.Actors) != 1 || len(s.Requests) != 1 || s.Coverage.Dropped != 7 {
		t.Fatalf("identity bound did not drop whole records: %+v", s.Coverage)
	}
}

func TestFullIdentityTTLQueriesDoNotAliasFreshSibling(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics, MaxStringBytes: 1, TTL: time.Hour})
	prefix := strings.Repeat("s", 128)
	for _, suffix := range []string{"/1", "/2"} {
		o.UpdateActor(ActorSnapshot{InstanceID: prefix + suffix, Path: "/actor" + suffix, Lifecycle: "running"})
		o.Record(requestEvent(prefix + suffix))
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
	for index := range o.events {
		if !o.events[index].retainedAt.IsZero() {
			o.events[index].retainedAt = old
		}
	}
	o.nextMapExpiry = time.Time{}
	o.mu.Unlock()
	o.Record(requestEvent(prefix + "/2"))
	o.UpdateActor(ActorSnapshot{InstanceID: prefix + "/2", Path: "/actor/2", Lifecycle: "running"})
	if o.FindRequests(Query{RequestID: prefix + "/1"}).Availability != Stale {
		t.Fatal("expired long request matched fresh sibling")
	}
	if p := o.FindRequests(Query{RequestID: prefix + "/2"}); p.Availability != Available || len(p.Requests) != 1 {
		t.Fatalf("fresh sibling request disappeared: %+v", p)
	}
	if _, status := o.InspectActor(prefix + "/1"); status != Stale {
		t.Fatal("expired full actor identity matched fresh sibling")
	}
	if _, status := o.InspectActor(prefix + "/2"); status != Available {
		t.Fatal("fresh actor sibling was marked stale")
	}
	if p := o.ReadEvents(Query{RequestID: prefix + "/1"}); p.Availability != Stale || len(p.Events) != 0 {
		t.Fatalf("expired request evidence matched fresh sibling: %+v", p)
	}
	if p := o.ReadEvents(Query{RequestID: prefix + "/2"}); len(p.Events) != 1 || p.Events[0].RequestID != prefix+"/2" {
		t.Fatalf("fresh event identity lost: %+v", p)
	}
}
