package prometheus

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kercylan98/vivid/pkg/observability"
)

func TestPressureCoverageDoesNotTurnUnknownIntoZero(t *testing.T) {
	now := time.Now()
	s := &source{snapshot: observability.Snapshot{At: now, Coverage: observability.Coverage{UnsampledErrors: 3, BufferItems: 1, OldestAt: now.Add(-2 * time.Second)}, Pressures: []observability.PressureSnapshot{
		{Component: observability.PressureRemotingOutbound, InstanceID: "private-peer-id", Availability: observability.Available, PendingItems: 2, ItemsKnown: true, EncodedKnown: true, EncodedItems: 1, EncodedBytes: 20},
		{Component: observability.PressureRemotingOutbound, Availability: observability.Stale, PendingItems: 999, ItemsKnown: true},
	}}}
	h, _ := NewHandler(s)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	body := w.Body.String()
	for _, part := range []string{`vivid_observation_unsampled_errors_total 3`, `vivid_observation_oldest_age_seconds 2`, `vivid_observation_pressure_pending_items{component="remoting.outbound"} 2`, `vivid_observation_pressure_pending_bytes_unknown_sources{component="remoting.outbound"} 1`, `vivid_observation_pressure_stale_sources{component="remoting.outbound"} 1`} {
		if !strings.Contains(body, part) {
			t.Fatalf("missing %s\n%s", part, body)
		}
	}
	if strings.Contains(body, "private-peer-id") || strings.Contains(body, `vivid_observation_pressure_pending_bytes{`) {
		t.Fatal("private/unknown pressure emitted")
	}
}

func TestPressureSkipsStoppedActorsAndStaleSubdimensions(t *testing.T) {
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics, TTL: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, life := range []string{"running", "stopped"} {
		observer.UpdateActor(observability.ActorSnapshot{InstanceID: life, Lifecycle: life, UpdatedAt: now, Mailbox: observability.MailboxPressure{Availability: observability.Available, UpdatedAt: now, User: observability.QueuePressure{Availability: observability.Available, UpdatedAt: now.Add(-2 * time.Second), Pending: 777}}})
	}
	h, _ := NewHandler(observer)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	body := w.Body.String()
	if !strings.Contains(body, `vivid_observation_pressure_sources{component="mailbox.user"} 1`) || !strings.Contains(body, `vivid_observation_pressure_stale_sources{component="mailbox.user"} 1`) || strings.Contains(body, `vivid_observation_pressure_pending_items{component="mailbox.user"}`) {
		t.Fatalf("stopped/stale pressure reported current: %s", body)
	}
}
