package receiver

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
)

// The Alertmanager fixtures in testdata/alertmanager are deliveries captured
// from Alertmanager 0.35.1. The two starts-at files are one firing alert
// before and after a second sender reported it with an earlier startsAt.
const (
	amSource   = "alertmanager-staging"
	amPath     = "/v1/webhooks/alertmanager/" + amSource
	amAuth     = "Bearer " + amSource + "-token"
	fpAM       = "76df4bbafe77627d"
	startsAM   = "2026-11-30T12:30:30Z"
	fpMoved    = "dabf50f977b90a00"
	startsLate = "2026-11-30T12:30:30Z"
)

// amHarness is the harness with a second source of type alertmanager.
func amHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, 10)
	addSource(t, h, amSource)
	h.cfg.Sources[len(h.cfg.Sources)-1].Type = config.TypeAlertmanager
	return h
}

func amFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "alertmanager", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (h *harness) amPost(name string) {
	h.t.Helper()
	if code := h.do(http.MethodPost, amPath, amAuth, amFixture(h.t, name)); code != http.StatusOK {
		h.t.Fatalf("POST %s: status = %d, want 200", name, code)
	}
}

func amName(fingerprint, startsAt string) string {
	ts, err := time.Parse(time.RFC3339, startsAt)
	if err != nil {
		panic(err)
	}
	return incident.Name(amSource, fingerprint, ts)
}

func TestAlertmanagerLifecycle(t *testing.T) {
	h := amHarness(t)

	h.amPost("firing")
	first := h.get(amName(fpAM, startsAM))
	s := first.Spec
	if s.State != v1alpha1.StateFiring || s.Source != amSource || s.Fingerprint != fpAM ||
		s.Service != "demo-worker" || s.AlertName != "OldestMessageAgeHigh" || s.EndsAt != nil {
		t.Fatalf("unexpected spec: %+v", s)
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"http://", "annotations", "synthetic", "prometheus.example", "severity", "groupKey"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("object contains %q: %s", leak, raw)
		}
	}

	h.amPost("firing-repeat")
	repeated := h.get(amName(fpAM, startsAM))
	if !repeated.Spec.LastReceivedAt.After(first.Spec.LastReceivedAt.Time) {
		t.Errorf("lastReceivedAt did not advance on the repeat")
	}

	h.amPost("resolved")
	resolved := h.get(amName(fpAM, startsAM))
	wantEnd, _ := time.Parse(time.RFC3339, "2026-11-30T12:32:30Z")
	if resolved.Spec.State != v1alpha1.StateResolved || resolved.Spec.EndsAt == nil || !resolved.Spec.EndsAt.Time.Equal(wantEnd) {
		t.Errorf("after the resolution: state %s, endsAt %v", resolved.Spec.State, resolved.Spec.EndsAt)
	}

	h.amPost("refire")
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents after the refire, want 2", n)
	}
	if s := h.get(amName(fpAM, "2026-11-30T12:33:20Z")).Spec.State; s != v1alpha1.StateFiring {
		t.Errorf("second episode state = %s, want firing", s)
	}
	if s := h.get(amName(fpAM, startsAM)).Spec.State; s != v1alpha1.StateResolved {
		t.Errorf("first episode state = %s, want resolved", s)
	}
}

func TestAlertmanagerTruncatedPayload(t *testing.T) {
	h := amHarness(t)
	h.amPost("truncated-firing")
	if n := len(h.incidents()); n != 1 {
		t.Fatalf("got %d incidents, want 1", n)
	}
	if got := testutil.ToFloat64(h.metrics.truncated); got != 1 {
		t.Errorf("truncated counter = %v, want 1", got)
	}
	h.amPost("truncated-resolved")
	if s := h.incidents()[0].Spec.State; s != v1alpha1.StateResolved {
		t.Errorf("state = %s, want resolved", s)
	}
}

// A source answers only under its own type.
func TestRoutingIsPerSourceType(t *testing.T) {
	h := amHarness(t)
	for _, c := range []struct {
		path, auth string
		want       int
	}{
		{amPath, amAuth, http.StatusOK},
		{"/v1/webhooks/grafana/" + amSource, amAuth, http.StatusNotFound},
		{"/v1/webhooks/grafana/" + sourceName, "Bearer " + token, http.StatusOK},
		{"/v1/webhooks/alertmanager/" + sourceName, "Bearer " + token, http.StatusNotFound},
		{"/v1/webhooks/alertmanager/", amAuth, http.StatusNotFound},
		{"/v1/webhooks/" + amSource, amAuth, http.StatusNotFound},
		{"/v1/webhooks//" + amSource, amAuth, http.StatusNotFound},
	} {
		if code := h.do(http.MethodPost, c.path, c.auth, []byte(`{"alerts":[]}`)); code != c.want {
			t.Errorf("%s: status = %d, want %d", c.path, code, c.want)
		}
	}
}

// Alertmanager keeps one alert per label set and moves its startsAt back when
// a second sender, such as the other Prometheus of a pair, reports an earlier
// one. That is the same episode: it stays one Incident, under the startsAt it
// was first stored with, and its resolution closes it.
func TestAlertmanagerEarlierStartsAtIsTheSameEpisode(t *testing.T) {
	h := amHarness(t)
	h.amPost("starts-at-first")
	first := h.get(amName(fpMoved, startsLate))

	h.amPost("starts-at-earlier")
	items := h.incidents()
	if len(items) != 1 {
		t.Fatalf("got %d incidents, want 1", len(items))
	}
	after := h.get(amName(fpMoved, startsLate))
	if !after.Spec.StartsAt.Equal(&first.Spec.StartsAt) {
		t.Errorf("startsAt changed: %v -> %v", first.Spec.StartsAt, after.Spec.StartsAt)
	}
	if !after.Spec.LastReceivedAt.After(first.Spec.LastReceivedAt.Time) {
		t.Errorf("lastReceivedAt did not advance")
	}

	// The resolution carries the earlier startsAt too.
	var p map[string]any
	if err := json.Unmarshal(amFixture(t, "starts-at-earlier"), &p); err != nil {
		t.Fatal(err)
	}
	a := p["alerts"].([]any)[0].(map[string]any)
	a["status"], a["endsAt"] = "resolved", "2026-11-30T12:50:00Z"
	resolved, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // a repeated resolution changes nothing
		if code := h.do(http.MethodPost, amPath, amAuth, resolved); code != http.StatusOK {
			t.Fatalf("resolution: status = %d", code)
		}
		items = h.incidents()
		if len(items) != 1 || items[0].Spec.State != v1alpha1.StateResolved {
			t.Fatalf("after the resolution: %d incidents, first state %s", len(items), items[0].Spec.State)
		}
	}
}

// A Grafana source keeps the old rule: another startsAt is another episode.
func TestGrafanaEarlierStartsAtIsAnotherEpisode(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "firing"))
	earlier := fixtureAlert(t, "firing")
	earlier["startsAt"] = "2026-11-30T12:20:00Z"
	h.mustPost(body(t, earlier))
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents, want 2", n)
	}
}

// An earlier episode that is already stored is not taken for a later one.
func TestAlertmanagerLaterStartsAtIsANewEpisode(t *testing.T) {
	h := amHarness(t)
	h.amPost("firing")
	h.amPost("resolved")
	h.amPost("refire")
	h.amPost("firing") // late repeat of the first episode: exact match, no adoption
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents, want 2", n)
	}
	if s := h.get(amName(fpAM, startsAM)).Spec.State; s != v1alpha1.StateResolved {
		t.Errorf("first episode state = %s, want resolved", s)
	}
}

// amAlert is the captured firing alert with the given status and times.
func amAlert(t *testing.T, status, startsAt, endsAt string) []byte {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(amFixture(t, "firing"), &p); err != nil {
		t.Fatal(err)
	}
	a := p["alerts"].([]any)[0].(map[string]any)
	a["status"], a["startsAt"], a["endsAt"] = status, startsAt, endsAt
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (h *harness) amSend(b []byte) {
	h.t.Helper()
	if code := h.do(http.MethodPost, amPath, amAuth, b); code != http.StatusOK {
		h.t.Fatalf("POST: status = %d, want 200", code)
	}
}

const zeroTime = "0001-01-01T00:00:00Z"

// Two Prometheus replicas usually differ by less than a second. The stored
// startsAt has whole seconds; the delivered one does not.
func TestAlertmanagerSubSecondStartsAt(t *testing.T) {
	for _, c := range []struct{ name, first, second string }{
		{"earlier within one second", "2026-11-30T12:30:30.6Z", "2026-11-30T12:30:30.3Z"},
		{"later within one second", "2026-11-30T12:30:30.3Z", "2026-11-30T12:30:30.6Z"},
		{"earlier across a second", "2026-11-30T12:30:31.1Z", "2026-11-30T12:30:30.8Z"},
		{"later across a second", "2026-11-30T12:30:30.8Z", "2026-11-30T12:30:31.1Z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := amHarness(t)
			h.amSend(amAlert(t, "firing", c.first, zeroTime))
			h.amSend(amAlert(t, "firing", c.second, zeroTime))
			if n := len(h.incidents()); n != 1 {
				t.Fatalf("got %d incidents after the second delivery, want 1", n)
			}
			h.amSend(amAlert(t, "resolved", c.second, "2026-11-30T12:40:00Z"))
			items := h.incidents()
			if len(items) != 1 || items[0].Spec.State != v1alpha1.StateResolved {
				t.Fatalf("after the resolution: %d incidents, first state %s", len(items), items[0].Spec.State)
			}
		})
	}
}

// After a restart Alertmanager can report a firing alert with a later
// startsAt than before. The alert was seen firing after that time, so it is
// the same episode, and the resolution under either startsAt closes it.
func TestAlertmanagerLaterStartsAtOfAFiringAlertIsTheSameEpisode(t *testing.T) {
	for _, resolvedWith := range []string{"2026-11-30T12:30:30Z", "2026-11-30T12:30:45Z"} {
		h := amHarness(t)
		h.amSend(amAlert(t, "firing", "2026-11-30T12:30:30Z", zeroTime))
		h.amSend(amAlert(t, "firing", "2026-11-30T12:30:45Z", zeroTime))
		if n := len(h.incidents()); n != 1 {
			t.Fatalf("got %d incidents, want 1", n)
		}
		h.amSend(amAlert(t, "resolved", resolvedWith, "2026-11-30T12:40:00Z"))
		items := h.incidents()
		if len(items) != 1 || items[0].Spec.State != v1alpha1.StateResolved {
			t.Fatalf("resolved with %s: %d incidents, first state %s", resolvedWith, len(items), items[0].Spec.State)
		}
	}
}

// A start after the last delivery of a firing incident is a new episode whose
// predecessor's resolution never arrived.
func TestAlertmanagerStartAfterTheLastDeliveryIsANewEpisode(t *testing.T) {
	h := amHarness(t)
	h.amSend(amAlert(t, "firing", "2026-11-30T12:30:30Z", zeroTime))
	// The harness clock stands at 2026-12-01T09:00Z plus a few seconds.
	h.amSend(amAlert(t, "firing", "2026-12-02T08:00:00Z", zeroTime))
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents, want 2", n)
	}
}

// A start after a resolved incident is a new episode even when it lies before
// the time the resolution was received.
func TestAlertmanagerStartAfterAResolutionIsANewEpisode(t *testing.T) {
	h := amHarness(t)
	h.amPost("firing")
	h.amPost("resolved")
	h.amPost("refire")
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents, want 2", n)
	}
}

// Alertmanager reports an alert resolved when it loses its senders, and
// firing again under the same startsAt when they return. The resolved
// incident stays resolved; the alert continues in a successor.
func TestAlertmanagerRefireWithTheSameStartsAtOpensASuccessor(t *testing.T) {
	h := amHarness(t)
	first := amName(fpAM, startsAM)
	second := incident.Successor(first)
	third := incident.Successor(second)

	h.amPost("firing")
	h.amPost("resolved")
	h.amPost("firing-repeat")
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents after the refire, want 2", n)
	}
	if s := h.get(first).Spec.State; s != v1alpha1.StateResolved {
		t.Errorf("first incident state = %s, want resolved", s)
	}
	succ, orig := h.get(second), h.get(first)
	if succ.Spec.State != v1alpha1.StateFiring || !succ.Spec.StartsAt.Equal(&orig.Spec.StartsAt) ||
		succ.Labels[v1alpha1.LabelFingerprint] != fpAM {
		t.Errorf("successor: state %s, startsAt %v, labels %v", succ.Spec.State, succ.Spec.StartsAt, succ.Labels)
	}

	// Its repeats and its resolution reach the successor, not the first one.
	h.amPost("firing-repeat")
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents after the repeat, want 2", n)
	}
	if again := h.get(second); !again.Spec.LastReceivedAt.After(succ.Spec.LastReceivedAt.Time) {
		t.Errorf("the successor's lastReceivedAt did not advance")
	}
	h.amPost("resolved")
	h.amPost("resolved") // a repeated resolution changes nothing
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents after the second resolution, want 2", n)
	}
	if s := h.get(second).Spec.State; s != v1alpha1.StateResolved {
		t.Errorf("successor state = %s, want resolved", s)
	}

	// A second refire continues the chain.
	h.amPost("firing")
	if n := len(h.incidents()); n != 3 {
		t.Fatalf("got %d incidents after the second refire, want 3", n)
	}
	if s := h.get(third).Spec.State; s != v1alpha1.StateFiring {
		t.Errorf("third incident state = %s, want firing", s)
	}
}

// A refire counts against the open-incident limit like any new incident.
func TestAlertmanagerRefireRespectsTheLimit(t *testing.T) {
	h := amHarness(t)
	h.cfg.MaxOpenIncidents = 1
	h.amPost("firing")
	h.amPost("resolved")
	other := amAlert(t, "firing", "2026-11-30T12:31:00Z", zeroTime)
	other = []byte(strings.ReplaceAll(string(other), fpAM, "ffff000000000001"))
	h.amSend(other)
	if code := h.do(http.MethodPost, amPath, amAuth, amFixture(t, "firing-repeat")); code != http.StatusInternalServerError {
		t.Fatalf("refire over the limit: status = %d, want 500", code)
	}
	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents, want 2", n)
	}
}
