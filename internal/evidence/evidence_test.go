package evidence

import (
	"strings"
	"testing"
	"time"
)

const (
	catalogPath = "../../examples/demo/knowledge/queries.yaml"
	scenarioDir = "../../testdata/incidents/"
)

var demoQueries = []string{
	"queue.oldest_message_age",
	"queue.oldest_message_age_window_start",
	"queue.enqueue_rate",
	"queue.dequeue_rate",
	"worker.ready_replicas",
	"worker.busy_ratio",
	"database.connection_wait_p95",
	"database.connection_headroom",
}

func ts(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func window(t *testing.T) Window {
	return Window{Start: ts(t, "2026-01-15T09:50:00Z"), End: ts(t, "2026-01-15T10:05:30Z")}
}

func catalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := LoadCatalog(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func source(t *testing.T, path, link string) *FixtureSource {
	t.Helper()
	s, err := NewFixtureSource(path, link, catalog(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCollectWorkerCapacity(t *testing.T) {
	link := "testdata/incidents/worker-capacity/measurements.yaml"
	s := source(t, scenarioDir+"worker-capacity/measurements.yaml", link)
	w := window(t)
	ev, err := s.Collect(demoQueries, w)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		value float64
		unit  string
	}{{240, "s"}, {20, "s"}, {12, "msg/s"}, {8, "msg/s"}, {2, "replicas"}, {0.97, "ratio"}, {12, "ms"}, {14, "connections"}}
	if len(ev) != len(want) {
		t.Fatalf("got %d evidence items, want %d", len(ev), len(want))
	}
	ids := []string{"E1", "E2", "E3", "E4", "E5", "E6", "E7", "E8"}
	for i, e := range ev {
		if e.ID != ids[i] || e.QueryID != demoQueries[i] {
			t.Errorf("item %d: id %q query %q", i, e.ID, e.QueryID)
		}
		if e.State != StateAvailable {
			t.Errorf("%s: state %q", e.QueryID, e.State)
		}
		if e.Value != want[i].value || e.Unit != want[i].unit {
			t.Errorf("%s: got %v %s, want %v %s", e.QueryID, e.Value, e.Unit, want[i].value, want[i].unit)
		}
		if !e.Start.Equal(w.Start) || !e.End.Equal(w.End) {
			t.Errorf("%s: window %v–%v", e.QueryID, e.Start, e.End)
		}
		if e.Source != "fixture" {
			t.Errorf("%s: source %q", e.QueryID, e.Source)
		}
	}
	if got := ev[0].Link; got != link+"#queue.oldest_message_age" {
		t.Errorf("E1 link = %q", got)
	}
	if got := ev[1].Link; got != link+"#queue.oldest_message_age" {
		t.Errorf("E2 link = %q, want the series it reads", got)
	}
	if !ev[0].ObservedAt.Equal(ts(t, "2026-01-15T10:05:00Z")) {
		t.Errorf("E1 observedAt = %v", ev[0].ObservedAt)
	}
	if !ev[1].ObservedAt.Equal(ts(t, "2026-01-15T09:50:00Z")) {
		t.Errorf("E2 observedAt = %v", ev[1].ObservedAt)
	}
}

func TestMissingZeroErrorAreDistinct(t *testing.T) {
	s := source(t, "testdata/states.yaml", "states.yaml")
	ev, err := s.Collect([]string{
		"worker.busy_ratio",            // one in-window sample with value 0
		"worker.ready_replicas",        // samples only outside the window
		"database.connection_headroom", // series absent
		"database.connection_wait_p95", // source reported an error
	}, window(t))
	if err != nil {
		t.Fatal(err)
	}
	if ev[0].State != StateAvailable || ev[0].Value != 0 {
		t.Errorf("zero sample: state %q value %v", ev[0].State, ev[0].Value)
	}
	if ev[1].State != StateMissing {
		t.Errorf("out-of-window samples: state %q", ev[1].State)
	}
	if ev[2].State != StateMissing {
		t.Errorf("absent series: state %q", ev[2].State)
	}
	if ev[3].State != StateError || ev[3].Detail != "prometheus: 503" {
		t.Errorf("errored series: state %q detail %q", ev[3].State, ev[3].Detail)
	}
	if !ev[1].ObservedAt.IsZero() || !ev[3].ObservedAt.IsZero() {
		t.Errorf("missing/error evidence must have zero observedAt")
	}
}

func TestIgnoresSamplesAfterWindowEnd(t *testing.T) {
	s := source(t, scenarioDir+"db-saturation/measurements.yaml", "m.yaml")
	ev, err := s.Collect([]string{"queue.oldest_message_age", "database.connection_headroom", "queue.dequeue_rate"}, window(t))
	if err != nil {
		t.Fatal(err)
	}
	if ev[0].Value != 240 {
		t.Errorf("oldest message age = %v, want 240 (value at 10:05, not the later 45)", ev[0].Value)
	}
	if ev[1].Value != 0 {
		t.Errorf("headroom = %v, want 0 (not the later 14)", ev[1].Value)
	}
	if ev[2].Value != 3 {
		t.Errorf("avg dequeue rate = %v, want 3 (later samples excluded)", ev[2].Value)
	}
}

func TestAggregatesUseTimestampsNotFileOrder(t *testing.T) {
	s := source(t, "testdata/shuffled.yaml", "shuffled.yaml")
	ev, err := s.Collect([]string{"queue.oldest_message_age", "queue.oldest_message_age_window_start"}, window(t))
	if err != nil {
		t.Fatal(err)
	}
	if ev[0].Value != 50 {
		t.Errorf("last = %v, want 50", ev[0].Value)
	}
	if ev[1].Value != 10 {
		t.Errorf("first = %v, want 10", ev[1].Value)
	}
}

func TestUnknownQueryIDIsError(t *testing.T) {
	s := source(t, "testdata/states.yaml", "states.yaml")
	_, err := s.Collect([]string{"nope.query"}, window(t))
	if err == nil || !strings.Contains(err.Error(), "nope.query") {
		t.Fatalf("err = %v, want one naming nope.query", err)
	}
}

func TestLoadErrorsNameTheFile(t *testing.T) {
	for _, path := range []string{"testdata/malformed.yaml", "testdata/unknown-field.yaml", "testdata/does-not-exist.yaml"} {
		_, err := NewFixtureSource(path, "x", catalog(t))
		if err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: err = %v, want one naming the file", path, err)
		}
	}
	if _, err := LoadCatalog("testdata/malformed.yaml"); err == nil || !strings.Contains(err.Error(), "testdata/malformed.yaml") {
		t.Errorf("catalog: err = %v, want one naming the file", err)
	}
}

func TestSampleWithoutValueIsRejected(t *testing.T) {
	_, err := NewFixtureSource("testdata/no-value.yaml", "x", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "testdata/no-value.yaml") || !strings.Contains(err.Error(), "database.connection_wait_p95") {
		t.Fatalf("err = %v, want one naming the file and the series", err)
	}
}

func TestNonFiniteValueIsErrorNotAvailable(t *testing.T) {
	s := source(t, "testdata/nonfinite.yaml", "x")
	ev, err := s.Collect([]string{"worker.busy_ratio", "database.connection_headroom", "database.connection_wait_p95"}, window(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ev {
		if e.State != StateError || e.Value != 0 || !e.ObservedAt.IsZero() {
			t.Errorf("%s: state %q value %v observedAt %v, want error with no value", e.QueryID, e.State, e.Value, e.ObservedAt)
		}
	}
}

func TestStaleSampleIsMissingForCurrentStateQueries(t *testing.T) {
	s := source(t, "testdata/stale.yaml", "x")
	ev, err := s.Collect([]string{"queue.oldest_message_age", "queue.oldest_message_age_window_start", "worker.busy_ratio"}, window(t))
	if err != nil {
		t.Fatal(err)
	}
	if ev[0].State != StateMissing {
		t.Errorf("last over a series whose newest sample is 15 min old: state %q, want missing", ev[0].State)
	}
	if ev[1].State != StateAvailable || ev[1].Value != 20 {
		t.Errorf("first (window-start baseline) must stay available: %q %v", ev[1].State, ev[1].Value)
	}
	if ev[2].State != StateAvailable {
		t.Errorf("sample 2 min before the window end is fresh: state %q", ev[2].State)
	}
}

func TestIsClass(t *testing.T) {
	for _, c := range []string{ClassUnreachable, ClassTimeout, ClassBadQuery, ClassMultipleSeries,
		ClassBadResponse, ClassNotANumber, ClassSourceDisabled, ClassForbidden, "not_attempted"} {
		if !IsClass(c) {
			t.Errorf("IsClass(%q) = false", c)
		}
	}
	for _, c := range []string{"", "Timeout", "connection refused", "x\ny"} {
		if IsClass(c) {
			t.Errorf("IsClass(%q) = true", c)
		}
	}
}
