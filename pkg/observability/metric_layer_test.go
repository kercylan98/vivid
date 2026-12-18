package observability

import (
	"fmt"
	"testing"
	"time"
)

func TestMetricLayerSeparatesQueueAndHandlerDurations(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics})
	for _, layer := range []string{"mailbox", "handler"} {
		duration := time.Millisecond
		if layer == "handler" {
			duration = 10 * time.Millisecond
		}
		o.Record(Event{Kind: KindMessage, Phase: PhaseReturn, Layer: layer, Outcome: OutcomeOK, Duration: duration})
	}
	s := o.SnapshotSystem()
	if len(s.Metrics) != 2 || s.Metrics[0].Layer != "handler" || s.Metrics[1].Layer != "mailbox" {
		t.Fatalf("queue and handler layers merged or unsorted: %+v", s.Metrics)
	}
	if s.Metrics[0].DurationSum != int64(10*time.Millisecond) || s.Metrics[1].DurationSum != int64(time.Millisecond) {
		t.Fatalf("duration scopes were mixed: %+v", s.Metrics)
	}
}

func TestMetricLayerUnknownNamesCannotCreateSeries(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics})
	for i := range 100 {
		o.Record(Event{Kind: KindMessage, Phase: PhaseReturn, Outcome: OutcomeOK, Layer: fmt.Sprintf("actor-secret-%d", i)})
	}
	o.Record(Event{Kind: KindMessage, Phase: PhaseReturn, Outcome: OutcomeOK})
	s := o.SnapshotSystem()
	if len(s.Metrics) != 2 || s.Metrics[0].Layer != "" || s.Metrics[0].Count != 1 || s.Metrics[1].Layer != "other" || s.Metrics[1].Count != 100 {
		t.Fatalf("unbounded layer labels or empty layer changed: %+v", s.Metrics)
	}
	if o.ReadEvents(Query{Limit: 1}).Events[0].Layer != "actor-secret-0" {
		t.Fatal("metric normalization changed bounded diagnostic evidence")
	}
}

func TestMetricLayersCoverRuntimeScopes(t *testing.T) {
	for _, layer := range []string{"", "other", "mailbox", "handler", "producer", "consumer", "subscription", "publisher", "store.get", "store.write", "raft.read", "raft.execute", "raft.apply", "raft.wal", "virtual.create", "virtual.activation", "virtual.discovery", "virtual.route", "virtual.lookup", "virtual.delivery", "virtual.state.restore", "virtual.state.save"} {
		if got := NormalizeMetricLayer(layer); got != layer {
			t.Fatalf("runtime layer %q became %q", layer, got)
		}
	}
	for _, layer := range []string{"127.0.0.1:9000", "user-123", "handler\nactor=secret", "MAILBOX"} {
		if NormalizeMetricLayer(layer) != "other" {
			t.Fatalf("custom layer escaped allowlist: %q", layer)
		}
	}
}
