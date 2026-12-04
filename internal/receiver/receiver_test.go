package receiver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr/funcr"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
	"github.com/meal/olorin/internal/testenv"
)

const (
	sourceName = "grafana-staging"
	token      = "test-token"
)

var clockStart = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// harness is one receiver wired to the shared API server, in its own
// namespace, with a clock that moves forward two seconds on every reading.
type harness struct {
	t         *testing.T
	c         client.Client
	watch     client.WithWatch
	ns        string
	tokenFile string
	cfg       *config.Config
	metrics   *Metrics
	rec       *Receiver

	mu    sync.Mutex
	ticks int
}

func newHarness(t *testing.T, maxOpen int) *harness {
	t.Helper()
	_, restCfg, c := testenv.Start(t)
	h := &harness{t: t, c: c, ns: testenv.Namespace(t, c)}
	w, err := client.NewWithWatch(restCfg, client.Options{Scheme: c.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	h.watch = w
	h.tokenFile = filepath.Join(t.TempDir(), "token")
	h.writeToken(token + "\n")
	h.cfg = &config.Config{
		Retention:        time.Hour,
		MaxOpenIncidents: maxOpen,
		Sources: []config.Source{{
			Name: sourceName, Type: "grafana", TokenFile: h.tokenFile,
			Cluster: "demo", Environment: "staging", ServiceLabel: "service",
			Services: []config.Service{{Name: "demo-worker", Namespace: "staging-demo"}}, StoredLabels: []string{"alertname", "service", "shard"},
		}},
	}
	h.metrics = NewMetrics(prometheus.NewRegistry())
	h.useClient(c)
	return h
}

func (h *harness) useClient(c client.Client) {
	h.rec = &Receiver{Client: c, Namespace: h.ns, Config: h.cfg, Now: h.now, Metrics: h.metrics}
}

func (h *harness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ticks++
	return clockStart.Add(time.Duration(h.ticks) * 2 * time.Second)
}

func (h *harness) writeToken(s string) {
	h.t.Helper()
	if err := os.WriteFile(h.tokenFile, []byte(s), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// do sends one request and returns the status code.
func (h *harness) do(method, path, auth string, body []byte) int {
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	h.rec.ServeHTTP(w, req)
	return w.Code
}

func (h *harness) post(body []byte) int {
	return h.do(http.MethodPost, "/v1/webhooks/grafana/"+sourceName, "Bearer "+token, body)
}

func (h *harness) mustPost(body []byte) {
	h.t.Helper()
	if code := h.post(body); code != http.StatusOK {
		h.t.Fatalf("POST status = %d, want 200", code)
	}
}

func (h *harness) incidents() []v1alpha1.Incident {
	h.t.Helper()
	var list v1alpha1.IncidentList
	if err := h.c.List(context.Background(), &list, client.InNamespace(h.ns)); err != nil {
		h.t.Fatal(err)
	}
	return list.Items
}

func (h *harness) get(name string) v1alpha1.Incident {
	h.t.Helper()
	var inc v1alpha1.Incident
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: h.ns, Name: name}, &inc); err != nil {
		h.t.Fatalf("get %s: %v", name, err)
	}
	return inc
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "grafana", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fixtureAlert returns the first alert of a captured payload as a generic map.
func fixtureAlert(t *testing.T, name string) map[string]any {
	t.Helper()
	var p struct {
		Alerts []map[string]any `json:"alerts"`
	}
	if err := json.Unmarshal(fixture(t, name), &p); err != nil {
		t.Fatal(err)
	}
	return p.Alerts[0]
}

// constructedAlert is the captured firing alert with another fingerprint.
func constructedAlert(t *testing.T, fingerprint string) map[string]any {
	a := fixtureAlert(t, "firing")
	a["fingerprint"] = fingerprint
	return a
}

func labelsOf(a map[string]any) map[string]any { return a["labels"].(map[string]any) }

func body(t *testing.T, alerts ...map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"alerts": alerts})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// nameOf is the object name of the captured firing episode.
func nameOf(fingerprint, startsAt string) string {
	ts, err := time.Parse(time.RFC3339, startsAt)
	if err != nil {
		panic(err)
	}
	return incident.Name(sourceName, fingerprint, ts)
}

const (
	fpDemo     = "4171c96da1dfa8ae"
	startsDemo = "2026-11-30T12:30:30Z"
)

func TestFiringCreatesIncident(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "firing"))

	items := h.incidents()
	if len(items) != 1 {
		t.Fatalf("got %d incidents, want 1", len(items))
	}
	inc := items[0]
	if inc.Name != nameOf(fpDemo, startsDemo) {
		t.Errorf("name = %s, want %s", inc.Name, nameOf(fpDemo, startsDemo))
	}
	s := inc.Spec
	if s.State != v1alpha1.StateFiring || s.Cluster != "demo" || s.Environment != "staging" ||
		s.Service != "demo-worker" || s.AlertName != "OldestMessageAgeHigh" || s.Source != sourceName || s.Fingerprint != fpDemo {
		t.Errorf("unexpected spec: %+v", s)
	}
	wantLabels := map[string]string{"alertname": "OldestMessageAgeHigh", "service": "demo-worker", "shard": "s0"}
	if fmt.Sprint(s.Labels) != fmt.Sprint(wantLabels) {
		t.Errorf("labels = %v, want %v", s.Labels, wantLabels)
	}
	if s.EndsAt != nil {
		t.Errorf("firing incident has endsAt %v", s.EndsAt)
	}
	if inc.Labels[v1alpha1.LabelSource] != sourceName || inc.Labels[v1alpha1.LabelFingerprint] != fpDemo {
		t.Errorf("object labels = %v", inc.Labels)
	}
	raw, err := json.Marshal(inc)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"http://", "https://", "annotations", "synthetic", "valueString", "grafana_folder", "localhost"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("object contains %q: %s", leak, raw)
		}
	}
	if got := testutil.ToFloat64(h.metrics.stored); got != 1 {
		t.Errorf("stored counter = %v, want 1", got)
	}
}

func TestRepeatAdvancesLastReceived(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "firing"))
	first := h.get(nameOf(fpDemo, startsDemo))
	h.mustPost(fixture(t, "firing-repeat"))

	if n := len(h.incidents()); n != 1 {
		t.Fatalf("got %d incidents, want 1", n)
	}
	second := h.get(nameOf(fpDemo, startsDemo))
	if !second.Spec.LastReceivedAt.After(first.Spec.LastReceivedAt.Time) {
		t.Errorf("lastReceivedAt %v did not advance past %v", second.Spec.LastReceivedAt, first.Spec.LastReceivedAt)
	}
	if !second.Spec.FirstReceivedAt.Equal(&first.Spec.FirstReceivedAt) {
		t.Errorf("firstReceivedAt changed: %v -> %v", first.Spec.FirstReceivedAt, second.Spec.FirstReceivedAt)
	}
}

func TestResolvedClosesIncident(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "resolved"))

	inc := h.get(nameOf(fpDemo, startsDemo))
	if inc.Spec.State != v1alpha1.StateResolved {
		t.Fatalf("state = %s, want resolved", inc.Spec.State)
	}
	want := fixtureAlert(t, "resolved")["endsAt"].(string)
	wantT, _ := time.Parse(time.RFC3339, want)
	if inc.Spec.EndsAt == nil || !inc.Spec.EndsAt.Time.Equal(wantT) {
		t.Errorf("endsAt = %v, want %s", inc.Spec.EndsAt, want)
	}
}

func TestRefireCreatesSecondIncident(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "resolved"))
	h.mustPost(fixture(t, "refire"))

	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents, want 2", n)
	}
	if s := h.get(nameOf(fpDemo, startsDemo)).Spec.State; s != v1alpha1.StateResolved {
		t.Errorf("first episode state = %s, want resolved", s)
	}
	refire := fixtureAlert(t, "refire")
	second := h.get(nameOf(refire["fingerprint"].(string), refire["startsAt"].(string)))
	if second.Spec.State != v1alpha1.StateFiring {
		t.Errorf("second episode state = %s, want firing", second.Spec.State)
	}
}

func TestLateFiringDoesNotReopen(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "resolved"))
	before := h.get(nameOf(fpDemo, startsDemo))
	h.mustPost(fixture(t, "firing-repeat"))

	if n := len(h.incidents()); n != 1 {
		t.Fatalf("got %d incidents, want 1", n)
	}
	after := h.get(nameOf(fpDemo, startsDemo))
	if after.Spec.State != v1alpha1.StateResolved {
		t.Errorf("state = %s, want resolved", after.Spec.State)
	}
	if !after.Spec.LastReceivedAt.After(before.Spec.LastReceivedAt.Time) {
		t.Errorf("lastReceivedAt did not advance: %v -> %v", before.Spec.LastReceivedAt, after.Spec.LastReceivedAt)
	}
}

func TestResolvedFirst(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "resolved"))

	items := h.incidents()
	if len(items) != 1 || items[0].Spec.State != v1alpha1.StateResolved {
		t.Fatalf("incidents = %+v, want one resolved", items)
	}
	if items[0].Spec.EndsAt == nil {
		t.Error("resolved-first incident has no endsAt")
	}
}

func TestTruncatedPayload(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "truncated-firing"))

	if n := len(h.incidents()); n != 2 {
		t.Fatalf("got %d incidents, want 2", n)
	}
	if got := testutil.ToFloat64(h.metrics.truncated); got != 1 {
		t.Errorf("truncated counter = %v, want 1", got)
	}
}

func TestConstructedMixedPayload(t *testing.T) {
	h := newHarness(t, 10)
	firing := constructedAlert(t, "fp-firing")
	resolved := constructedAlert(t, "fp-resolved")
	resolved["status"] = "resolved"
	resolved["endsAt"] = "2026-11-30T12:40:00Z"
	h.mustPost(body(t, firing, resolved))

	items := h.incidents()
	if len(items) != 2 {
		t.Fatalf("got %d incidents, want 2", len(items))
	}
	if s := h.get(nameOf("fp-firing", startsDemo)).Spec.State; s != v1alpha1.StateFiring {
		t.Errorf("fp-firing state = %s", s)
	}
	if s := h.get(nameOf("fp-resolved", startsDemo)).Spec.State; s != v1alpha1.StateResolved {
		t.Errorf("fp-resolved state = %s", s)
	}
}

func TestConstructedSameEpisodeTwice(t *testing.T) {
	for _, order := range []string{"firing-first", "resolved-first"} {
		t.Run(order, func(t *testing.T) {
			h := newHarness(t, 10)
			firing := constructedAlert(t, "fp-same")
			resolved := constructedAlert(t, "fp-same")
			resolved["status"] = "resolved"
			resolved["endsAt"] = "2026-11-30T12:40:00Z"
			alerts := []map[string]any{firing, resolved}
			if order == "resolved-first" {
				alerts = []map[string]any{resolved, firing}
			}
			h.mustPost(body(t, alerts...))

			items := h.incidents()
			if len(items) != 1 || items[0].Spec.State != v1alpha1.StateResolved {
				t.Fatalf("incidents = %+v, want one resolved", items)
			}
		})
	}
}

func TestConstructedInvalidEntries(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		mutate func(a map[string]any)
	}{
		{"missing fingerprint", reasonMissingField, func(a map[string]any) { delete(a, "fingerprint") }},
		{"missing alertname", reasonMissingField, func(a map[string]any) { delete(labelsOf(a), "alertname") }},
		{"missing status", reasonMissingField, func(a map[string]any) { delete(a, "status") }},
		{"zero startsAt", reasonBadStartsAt, func(a map[string]any) { a["startsAt"] = "0001-01-01T00:00:00Z" }},
		{"unparseable startsAt", reasonBadStartsAt, func(a map[string]any) { a["startsAt"] = "yesterday" }},
		{"missing startsAt", reasonBadStartsAt, func(a map[string]any) { delete(a, "startsAt") }},
		{"status pending", reasonBadStatus, func(a map[string]any) { a["status"] = "pending" }},
		{"service other", reasonUnknownService, func(a map[string]any) { labelsOf(a)["service"] = "other" }},
		{"fingerprint not a label value", reasonBadLabelValue, func(a map[string]any) { a["fingerprint"] = "not a label!" }},
		{"fingerprint too long for a label value", reasonBadLabelValue, func(a map[string]any) { a["fingerprint"] = strings.Repeat("f", 64) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 10)
			bad := constructedAlert(t, "fp-bad")
			tc.mutate(bad)
			valid := constructedAlert(t, "fp-valid")
			h.mustPost(body(t, bad, valid))

			items := h.incidents()
			if len(items) != 1 || items[0].Spec.Fingerprint != "fp-valid" {
				t.Fatalf("incidents = %+v, want only fp-valid", items)
			}
			if got := testutil.ToFloat64(h.metrics.skipped.WithLabelValues(tc.reason)); got != 1 {
				t.Errorf("skipped{%s} = %v, want 1", tc.reason, got)
			}
		})
	}
}

// An entry that does not decode is skipped as malformed; the others are stored.
func TestConstructedMalformedEntries(t *testing.T) {
	cases := map[string]any{
		"numeric fingerprint":  func() any { a := constructedAlert(t, "fp-bad"); a["fingerprint"] = 123; return a }(),
		"numeric label value":  func() any { a := constructedAlert(t, "fp-bad"); labelsOf(a)["shard"] = 7; return a }(),
		"labels not an object": func() any { a := constructedAlert(t, "fp-bad"); a["labels"] = []string{"x"}; return a }(),
		"entry is a string":    "firing",
		"entry is a number":    42,
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 10)
			b, err := json.Marshal(map[string]any{"alerts": []any{bad, constructedAlert(t, "fp-valid")}})
			if err != nil {
				t.Fatal(err)
			}
			h.mustPost(b)

			items := h.incidents()
			if len(items) != 1 || items[0].Spec.Fingerprint != "fp-valid" {
				t.Fatalf("incidents = %+v, want only fp-valid", items)
			}
			if got := testutil.ToFloat64(h.metrics.skipped.WithLabelValues(reasonMalformed)); got != 1 {
				t.Errorf("skipped{%s} = %v, want 1", reasonMalformed, got)
			}
			if got := testutil.ToFloat64(h.metrics.received); got != 2 {
				t.Errorf("received counter = %v, want 2", got)
			}
		})
	}
}

// Alert names and stored label values are free text: they go to spec, not to
// metadata labels, so any rule name is stored.
func TestConstructedFreeTextLabels(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(a map[string]any)
		alert  string
		labels map[string]v1alpha1.LabelValue
	}{
		{"alertname with spaces", func(a map[string]any) { labelsOf(a)["alertname"] = "High queue age" },
			"High queue age", map[string]v1alpha1.LabelValue{"alertname": "High queue age", "service": "demo-worker", "shard": "s0"}},
		{"alertname with symbols", func(a map[string]any) { labelsOf(a)["alertname"] = "CPU > 90%" },
			"CPU > 90%", map[string]v1alpha1.LabelValue{"alertname": "CPU > 90%", "service": "demo-worker", "shard": "s0"}},
		{"alertname with parentheses", func(a map[string]any) { labelsOf(a)["alertname"] = "Disk usage (root)" },
			"Disk usage (root)", map[string]v1alpha1.LabelValue{"alertname": "Disk usage (root)", "service": "demo-worker", "shard": "s0"}},
		{"instance address", func(a map[string]any) { labelsOf(a)["instance"] = "10.0.0.1:9100" },
			"OldestMessageAgeHigh", map[string]v1alpha1.LabelValue{"alertname": "OldestMessageAgeHigh", "service": "demo-worker", "shard": "s0", "instance": "10.0.0.1:9100"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 10)
			h.cfg.Sources[0].StoredLabels = append(h.cfg.Sources[0].StoredLabels, "instance")
			a := constructedAlert(t, "fp-free")
			tc.mutate(a)
			h.mustPost(body(t, a))

			inc := h.get(nameOf("fp-free", startsDemo))
			if inc.Spec.AlertName != tc.alert {
				t.Errorf("alertName = %q, want %q", inc.Spec.AlertName, tc.alert)
			}
			if !reflect.DeepEqual(inc.Spec.Labels, tc.labels) {
				t.Errorf("labels = %v, want %v", inc.Spec.Labels, tc.labels)
			}
			if inc.Spec.State != v1alpha1.StateFiring {
				t.Errorf("state = %s, want firing", inc.Spec.State)
			}
			for _, reason := range []string{reasonBadLabelValue, reasonMissingField} {
				if got := testutil.ToFloat64(h.metrics.skipped.WithLabelValues(reason)); got != 0 {
					t.Errorf("skipped{%s} = %v, want 0", reason, got)
				}
			}
		})
	}
}

// Values longer than the bound are cut on a UTF-8 boundary and stored.
func TestConstructedLongValuesAreTruncated(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(a map[string]any)
		shard     string // the stored shard label
		alertName string
		count     float64
	}{
		{"ASCII label value", func(a map[string]any) { labelsOf(a)["shard"] = strings.Repeat("s", 300) },
			strings.Repeat("s", 256), "OldestMessageAgeHigh", 1},
		// 'x' then two-byte runes: byte 256 falls inside a rune, so the cut
		// keeps 255 bytes.
		{"cut inside a multi-byte rune", func(a map[string]any) { labelsOf(a)["shard"] = "x" + strings.Repeat("é", 150) },
			"x" + strings.Repeat("é", 127), "OldestMessageAgeHigh", 1},
		// The alert name is stored twice: spec.alertName and labels.alertname.
		{"alert name", func(a map[string]any) { labelsOf(a)["alertname"] = strings.Repeat("N", 300) },
			"s0", strings.Repeat("N", 256), 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 10)
			a := constructedAlert(t, "fp-long")
			tc.mutate(a)
			h.mustPost(body(t, a))

			inc := h.get(nameOf("fp-long", startsDemo))
			shard := string(inc.Spec.Labels["shard"])
			if shard != tc.shard {
				t.Errorf("shard = %q (%d bytes), want %q (%d bytes)", shard, len(shard), tc.shard, len(tc.shard))
			}
			if inc.Spec.AlertName != tc.alertName || string(inc.Spec.Labels["alertname"]) != tc.alertName {
				t.Errorf("alertName = %q, labels.alertname = %q, want %q", inc.Spec.AlertName, inc.Spec.Labels["alertname"], tc.alertName)
			}
			for k, v := range inc.Spec.Labels {
				if len(v) > v1alpha1.MaxTextLength || !utf8.ValidString(string(v)) {
					t.Errorf("label %s: %d bytes, valid UTF-8 %v", k, len(v), utf8.ValidString(string(v)))
				}
			}
			if got := testutil.ToFloat64(h.metrics.truncatedValues); got != tc.count {
				t.Errorf("truncated-values counter = %v, want %v", got, tc.count)
			}
			if got := testutil.ToFloat64(h.metrics.stored); got != 1 {
				t.Errorf("stored counter = %v, want 1", got)
			}
		})
	}
}

// captureLog sends the receiver's log to a buffer for the rest of the test.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	var mu sync.Mutex
	saved := log
	log = funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		buf.WriteString(prefix + " " + args + "\n")
	}, funcr.Options{})
	t.Cleanup(func() { log = saved })
	return &buf
}

func TestSkipLogNamesTheAlert(t *testing.T) {
	h := newHarness(t, 10)
	logged := captureLog(t)
	bad := constructedAlert(t, "not a label!")
	labelsOf(bad)["alertname"] = "High queue age"
	long := constructedAlert(t, strings.Repeat("f", 1000))
	labelsOf(long)["alertname"] = strings.Repeat("N", 1000)
	h.mustPost(body(t, bad, long))

	out := logged.String()
	for _, want := range []string{`"alertname"="High queue age"`, `"fingerprint"="not a label!"`, `"reason"="bad_label_value"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
	if !strings.Contains(out, `"alertname"="`+strings.Repeat("N", 256)+`"`) ||
		!strings.Contains(out, `"fingerprint"="`+strings.Repeat("f", 256)+`"`) {
		t.Errorf("log lacks the bounded alertname and fingerprint:\n%s", out)
	}
	if strings.Contains(out, strings.Repeat("N", 257)) || strings.Contains(out, strings.Repeat("f", 257)) {
		t.Errorf("log carries an unbounded value:\n%s", out)
	}
}

// There is no per-request alert cap: the body limit is the bound, and every
// valid alert of an accepted body is stored before the 200.
func TestConstructedManyAlertsAreAllStored(t *testing.T) {
	h := newHarness(t, 1000)
	const n = 201
	alerts := make([]map[string]any, n)
	for i := range alerts {
		alerts[i] = constructedAlert(t, fmt.Sprintf("fp-%03d", i))
	}
	b := body(t, alerts...)
	if len(b) > MaxBodyBytes {
		t.Fatalf("test setup: body of %d bytes exceeds the limit", len(b))
	}
	h.mustPost(b)

	if got := len(h.incidents()); got != n {
		t.Errorf("got %d incidents, want %d", got, n)
	}
	if got := testutil.ToFloat64(h.metrics.stored); got != n {
		t.Errorf("stored counter = %v, want %d", got, n)
	}
}

func TestAuth(t *testing.T) {
	h := newHarness(t, 10)
	path := "/v1/webhooks/grafana/" + sourceName
	for name, auth := range map[string]string{
		"wrong token":  "Bearer nope",
		"no header":    "",
		"basic scheme": "Basic " + token,
		"empty bearer": "Bearer ",
		"bare bearer":  "Bearer",
	} {
		t.Run(name, func(t *testing.T) {
			if code := h.do(http.MethodPost, path, auth, fixture(t, "firing")); code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", code)
			}
		})
	}
	if n := len(h.incidents()); n != 0 {
		t.Errorf("%d incidents stored by rejected requests", n)
	}
}

func TestTokenFileProblems(t *testing.T) {
	h := newHarness(t, 10)
	path := "/v1/webhooks/grafana/" + sourceName

	h.writeToken("")
	for _, auth := range []string{"Bearer " + token, "Bearer ", "Bearer x", ""} {
		if code := h.do(http.MethodPost, path, auth, fixture(t, "firing")); code != http.StatusUnauthorized {
			t.Errorf("empty token file, auth %q: status = %d, want 401", auth, code)
		}
	}
	h.writeToken(" \n")
	if code := h.do(http.MethodPost, path, "Bearer ", fixture(t, "firing")); code != http.StatusUnauthorized {
		t.Errorf("blank token file, empty bearer: status = %d, want 401", code)
	}

	if os.Geteuid() != 0 {
		h.writeToken(token)
		if err := os.Chmod(h.tokenFile, 0); err != nil {
			t.Fatal(err)
		}
		for _, auth := range []string{"Bearer " + token, "Bearer "} {
			if code := h.do(http.MethodPost, path, auth, fixture(t, "firing")); code != http.StatusUnauthorized {
				t.Errorf("unreadable token file, auth %q: status = %d, want 401", auth, code)
			}
		}
	}

	if err := os.Remove(h.tokenFile); err != nil {
		t.Fatal(err)
	}
	for _, auth := range []string{"Bearer " + token, "Bearer ", ""} {
		if code := h.do(http.MethodPost, path, auth, fixture(t, "firing")); code != http.StatusUnauthorized {
			t.Errorf("missing token file, auth %q: status = %d, want 401", auth, code)
		}
	}
	if n := len(h.incidents()); n != 0 {
		t.Errorf("%d incidents stored by rejected requests", n)
	}
}

func TestTokenRotation(t *testing.T) {
	h := newHarness(t, 10)
	path := "/v1/webhooks/grafana/" + sourceName
	if code := h.do(http.MethodPost, path, "Bearer "+token, fixture(t, "firing")); code != http.StatusOK {
		t.Fatalf("before rotation: status = %d, want 200", code)
	}
	h.writeToken("rotated-token\n")
	if code := h.do(http.MethodPost, path, "Bearer "+token, fixture(t, "firing")); code != http.StatusUnauthorized {
		t.Errorf("old token after rotation: status = %d, want 401", code)
	}
	if code := h.do(http.MethodPost, path, "Bearer rotated-token", fixture(t, "firing")); code != http.StatusOK {
		t.Errorf("new token: status = %d, want 200", code)
	}
}

func TestRouting(t *testing.T) {
	h := newHarness(t, 10)
	good := "/v1/webhooks/grafana/" + sourceName
	auth := "Bearer " + token

	if code := h.do(http.MethodPost, "/v1/webhooks/grafana/unknown", auth, fixture(t, "firing")); code != http.StatusNotFound {
		t.Errorf("unknown source: status = %d, want 404", code)
	}
	for _, p := range []string{"/", "/v1/webhooks/grafana/", "/v1/webhooks/grafana/" + sourceName + "/extra", "/v1/webhooks/other/" + sourceName} {
		if code := h.do(http.MethodPost, p, auth, fixture(t, "firing")); code != http.StatusNotFound {
			t.Errorf("path %s: status = %d, want 404", p, code)
		}
	}
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		if code := h.do(m, good, auth, nil); code != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want 405", m, code)
		}
	}
	if code := h.do(http.MethodPost, good, auth, []byte(strings.Repeat("a", MaxBodyBytes+1))); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: status = %d, want 413", code)
	}
	for _, b := range []string{"{", "null", "[]", `"x"`, "42", "{}", `{"alerts":null}`, `{"alerts":{}}`, `{"alerts":"x"}`, `{"alerts":[],"truncatedAlerts":"x"}`} {
		if code := h.do(http.MethodPost, good, auth, []byte(b)); code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", b, code)
		}
	}
	if code := h.do(http.MethodPost, good, auth, []byte(`{"alerts":[]}`)); code != http.StatusOK {
		t.Errorf("empty alert list: status = %d, want 200", code)
	}
	if n := len(h.incidents()); n != 0 {
		t.Errorf("%d incidents stored", n)
	}
}

func TestOpenIncidentLimit(t *testing.T) {
	h := newHarness(t, 2)
	a, b, c := constructedAlert(t, "fp-a"), constructedAlert(t, "fp-b"), constructedAlert(t, "fp-c")
	h.mustPost(body(t, a))
	h.mustPost(body(t, b))

	if code := h.post(body(t, c)); code != http.StatusInternalServerError {
		t.Fatalf("third firing: status = %d, want 500", code)
	}
	if got := testutil.ToFloat64(h.metrics.limitRefusals); got != 1 {
		t.Errorf("limit counter = %v, want 1", got)
	}
	if n := len(h.incidents()); n != 2 {
		t.Errorf("got %d incidents, want 2", n)
	}

	h.mustPost(body(t, a)) // a repeat of an existing incident always goes through

	d := constructedAlert(t, "fp-d")
	d["status"] = "resolved"
	d["endsAt"] = "2026-11-30T12:40:00Z"
	h.mustPost(body(t, d)) // already resolved: no open incident is added

	resolveA := constructedAlert(t, "fp-a")
	resolveA["status"] = "resolved"
	resolveA["endsAt"] = "2026-11-30T12:40:00Z"
	h.mustPost(body(t, resolveA))
	h.mustPost(body(t, c)) // room again

	if n := len(h.incidents()); n != 4 {
		t.Errorf("got %d incidents, want 4", n)
	}
}

func TestConcurrentDeliveries(t *testing.T) {
	h := newHarness(t, 10)
	firing, resolved := fixture(t, "firing"), fixture(t, "resolved")
	const n = 20
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b := firing
			if i%2 == 1 {
				b = resolved
			}
			codes[i] = h.post(b)
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("delivery %d: status = %d, want 200", i, code)
		}
	}
	items := h.incidents()
	if len(items) != 1 || items[0].Spec.State != v1alpha1.StateResolved {
		t.Fatalf("incidents = %+v, want one resolved", items)
	}
}

func TestWriteFailureAnswers500(t *testing.T) {
	h := newHarness(t, 10)
	failing := interceptor.NewClient(h.watch, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return errors.New("injected create failure")
		},
	})
	h.useClient(failing)
	if code := h.post(fixture(t, "firing")); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
	if got := testutil.ToFloat64(h.metrics.writeFailures); got != 1 {
		t.Errorf("write-failure counter = %v, want 1", got)
	}
	if n := len(h.incidents()); n != 0 {
		t.Fatalf("%d incidents stored by the failed write", n)
	}

	h.useClient(h.c)
	h.mustPost(fixture(t, "firing"))
	h.get(nameOf(fpDemo, startsDemo))
}

func TestListFailureAnswers500(t *testing.T) {
	h := newHarness(t, 10)
	failing := interceptor.NewClient(h.watch, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("injected list failure")
		},
	})
	h.useClient(failing)
	if code := h.post(fixture(t, "firing")); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
	if got := testutil.ToFloat64(h.metrics.writeFailures); got != 1 {
		t.Errorf("write-failure counter = %v, want 1", got)
	}
}

func TestPartialFailureIsSafeToRepeat(t *testing.T) {
	h := newHarness(t, 10)
	var creates atomic.Int32
	failing := interceptor.NewClient(h.watch, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if creates.Add(1) == 2 {
				return errors.New("injected create failure")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	h.useClient(failing)
	if code := h.post(fixture(t, "truncated-firing")); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
	if n := len(h.incidents()); n != 1 {
		t.Fatalf("got %d incidents after the partial failure, want 1", n)
	}

	h.useClient(h.c)
	h.mustPost(fixture(t, "truncated-firing"))
	if n := len(h.incidents()); n != 2 {
		t.Errorf("got %d incidents after the repeat, want 2", n)
	}
}

func TestConflictRetriesExhausted(t *testing.T) {
	h := newHarness(t, 10)
	h.mustPost(fixture(t, "firing"))
	var updates atomic.Int32
	failing := interceptor.NewClient(h.watch, interceptor.Funcs{
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			updates.Add(1)
			return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("incidents").GroupResource(), "x", errors.New("injected"))
		},
	})
	h.useClient(failing)
	if code := h.post(fixture(t, "firing-repeat")); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
	if got := updates.Load(); got != ConflictRetries+1 {
		t.Errorf("update attempts = %d, want %d (one attempt plus %d retries)", got, ConflictRetries+1, ConflictRetries)
	}
	if got := testutil.ToFloat64(h.metrics.writeFailures); got != 1 {
		t.Errorf("write-failure counter = %v, want 1", got)
	}
}

func TestOpenIncidentLimitIsPerSource(t *testing.T) {
	h := newHarness(t, 1)
	otherToken := filepath.Join(t.TempDir(), "token-other")
	if err := os.WriteFile(otherToken, []byte("other-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := h.cfg.Sources[0]
	other.Name, other.TokenFile = "grafana-other", otherToken
	h.cfg.Sources = append(h.cfg.Sources, other)

	h.mustPost(body(t, constructedAlert(t, "fp-a1")))
	if code := h.post(body(t, constructedAlert(t, "fp-a2"))); code != http.StatusInternalServerError {
		t.Fatalf("source A over its limit: status = %d, want 500", code)
	}
	code := h.do(http.MethodPost, "/v1/webhooks/grafana/grafana-other", "Bearer other-token", body(t, constructedAlert(t, "fp-b1")))
	if code != http.StatusOK {
		t.Fatalf("source B under its own limit: status = %d, want 200", code)
	}
	if n := len(h.incidents()); n != 2 {
		t.Errorf("got %d incidents, want 2", n)
	}
}

func TestOpenIncidentLimitHoldsUnderConcurrency(t *testing.T) {
	h := newHarness(t, 3)
	const n = 20
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = h.post(body(t, constructedAlert(t, fmt.Sprintf("fp-%02d", i))))
		}()
	}
	wg.Wait()
	ok, refused := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusInternalServerError:
			refused++
		}
	}
	if ok != 3 || refused != n-3 {
		t.Errorf("200s = %d, 500s = %d, want 3 and %d", ok, refused, n-3)
	}
	if got := len(h.incidents()); got != 3 {
		t.Errorf("got %d incidents, want exactly 3", got)
	}
}

// addSource adds a second source and returns the path and bearer header for it.
func addSource(t *testing.T, h *harness, name string) (path, auth string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token-"+name)
	if err := os.WriteFile(file, []byte(name+"-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := h.cfg.Sources[0]
	src.Name, src.TokenFile = name, file
	h.cfg.Sources = append(h.cfg.Sources, src)
	return "/v1/webhooks/grafana/" + name, "Bearer " + name + "-token"
}

// blockSourceCreates makes Create of an incident of source block until release
// is closed; entered receives one value per blocked create.
func blockSourceCreates(h *harness, source string, entered chan<- struct{}, release <-chan struct{}) client.Client {
	return interceptor.NewClient(h.watch, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if inc, ok := obj.(*v1alpha1.Incident); ok && inc.Spec.Source == source {
				entered <- struct{}{}
				<-release
			}
			return c.Create(ctx, obj, opts...)
		},
	})
}

func TestLimitLockIsPerSource(t *testing.T) {
	h := newHarness(t, 10)
	pathB, authB := addSource(t, h, "grafana-other")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.useClient(blockSourceCreates(h, sourceName, entered, release))

	aDone := make(chan int, 1)
	go func() { aDone <- h.post(body(t, constructedAlert(t, "fp-a"))) }()
	<-entered // A holds its limit lock, blocked inside Create

	bDone := make(chan int, 1)
	go func() { bDone <- h.do(http.MethodPost, pathB, authB, body(t, constructedAlert(t, "fp-b"))) }()
	select {
	case code := <-bDone:
		if code != http.StatusOK {
			t.Errorf("source B: status = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Error("source B is stalled behind source A's lock")
	}
	close(release)
	if code := <-aDone; code != http.StatusOK {
		t.Errorf("source A: status = %d, want 200", code)
	}
}

func TestLimitLockHonorsContext(t *testing.T) {
	h := newHarness(t, 10)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.useClient(blockSourceCreates(h, sourceName, entered, release))

	aDone := make(chan int, 1)
	go func() { aDone <- h.post(body(t, constructedAlert(t, "fp-a"))) }()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/grafana/"+sourceName,
		strings.NewReader(string(body(t, constructedAlert(t, "fp-waiting"))))).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	waiting := make(chan struct{})
	go func() { h.rec.ServeHTTP(w, req); close(waiting) }()

	select {
	case <-waiting:
		t.Fatal("second request did not wait for the lock")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled request still waits for the lock")
	}
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
	if got := testutil.ToFloat64(h.metrics.writeFailures); got != 1 {
		t.Errorf("write-failure counter = %v, want 1", got)
	}
	close(release)
	<-aDone
	items := h.incidents()
	if len(items) != 1 || items[0].Spec.Fingerprint != "fp-a" {
		t.Errorf("incidents = %+v, want only fp-a", items)
	}
}

// If the incident is deleted between the existence check and the retry (and
// another one has taken its place under the limit), the re-create still has to
// pass the limit.
func TestLimitHoldsWhenIncidentVanishesMidStore(t *testing.T) {
	h := newHarness(t, 1)
	h.mustPost(body(t, constructedAlert(t, "fp-a")))
	var once sync.Once
	racer := interceptor.NewClient(h.watch, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			var err error
			once.Do(func() {
				ctx := context.Background()
				if err = c.Delete(ctx, obj); err != nil {
					return
				}
				other := &v1alpha1.Incident{Spec: incident.New(incident.Identity{
					Source: sourceName, Cluster: "demo", Environment: "staging", AlertName: "X",
					Service: "demo-worker", Fingerprint: "fp-x", StartsAt: clockStart,
				}, incident.Observation{State: v1alpha1.StateFiring, ReceivedAt: clockStart})}
				other.Namespace, other.Name = h.ns, "inc-x"
				other.Labels = map[string]string{v1alpha1.LabelSource: sourceName, v1alpha1.LabelState: "firing"}
				if err = c.Create(ctx, other); err != nil {
					return
				}
				err = apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("incidents").GroupResource(), obj.GetName(), errors.New("injected"))
			})
			if err != nil {
				return err
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	h.useClient(racer)
	if code := h.post(body(t, constructedAlert(t, "fp-a"))); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (re-create must go through the limit)", code)
	}
	if got := testutil.ToFloat64(h.metrics.limitRefusals); got != 1 {
		t.Errorf("limit counter = %v, want 1", got)
	}
	for _, inc := range h.incidents() {
		if inc.Spec.Fingerprint == "fp-a" {
			t.Errorf("fp-a was re-created past the limit")
		}
	}
}

// Metadata labels are mutable, so the count trusts spec.source.
func TestLimitIgnoresMislabelledIncidents(t *testing.T) {
	h := newHarness(t, 1)
	foreign := incident.New(incident.Identity{
		Source: "grafana-other", Cluster: "demo", Environment: "staging", AlertName: "X",
		Service: "demo-worker", Fingerprint: "fp-foreign", StartsAt: clockStart,
	}, incident.Observation{State: v1alpha1.StateFiring, ReceivedAt: clockStart})
	obj := &v1alpha1.Incident{Spec: foreign}
	obj.Namespace, obj.Name = h.ns, "inc-foreign"
	obj.Labels = map[string]string{v1alpha1.LabelSource: sourceName, v1alpha1.LabelState: "firing"}
	if err := h.c.Create(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	h.mustPost(body(t, constructedAlert(t, "fp-a")))
}

// The object's state label follows spec.state.
func TestStateLabelFollowsSpec(t *testing.T) {
	h := newHarness(t, 10)
	stateLabel := func(fp string) string {
		return h.get(nameOf(fp, startsDemo)).Labels[v1alpha1.LabelState]
	}
	h.mustPost(fixture(t, "firing"))
	if got := stateLabel(fpDemo); got != "firing" {
		t.Errorf("after firing: state label = %q, want firing", got)
	}
	h.mustPost(fixture(t, "resolved"))
	if got := stateLabel(fpDemo); got != "resolved" {
		t.Errorf("after resolved: state label = %q, want resolved", got)
	}
	h.mustPost(fixture(t, "firing-repeat")) // late firing: stays resolved
	if got := stateLabel(fpDemo); got != "resolved" {
		t.Errorf("after a late firing: state label = %q, want resolved", got)
	}

	first := constructedAlert(t, "fp-resolved-first")
	first["status"], first["endsAt"] = "resolved", "2026-11-30T12:40:00Z"
	h.mustPost(body(t, first))
	if got := stateLabel("fp-resolved-first"); got != "resolved" {
		t.Errorf("created resolved: state label = %q, want resolved", got)
	}
}

// The open-incident count reads only the source's firing incidents, however
// many resolved ones retention still keeps.
func TestLimitCountListsOnlyFiring(t *testing.T) {
	h := newHarness(t, 3)
	for i := range 6 {
		a := constructedAlert(t, fmt.Sprintf("fp-resolved-%d", i))
		a["status"], a["endsAt"] = "resolved", "2026-11-30T12:40:00Z"
		h.mustPost(body(t, a))
	}
	h.mustPost(body(t, constructedAlert(t, "fp-open")))

	var mu sync.Mutex
	var selectors []string
	var returned []int
	h.useClient(interceptor.NewClient(h.watch, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			err := c.List(ctx, list, opts...)
			var lo client.ListOptions
			lo.ApplyOptions(opts)
			mu.Lock()
			defer mu.Unlock()
			if lo.LabelSelector != nil {
				selectors = append(selectors, lo.LabelSelector.String())
			}
			if l, ok := list.(*v1alpha1.IncidentList); ok {
				returned = append(returned, len(l.Items))
			}
			return err
		},
	}))
	h.mustPost(body(t, constructedAlert(t, "fp-new")))

	if len(returned) != 1 || returned[0] != 1 {
		t.Errorf("count List returned %v items, want one List returning 1 (fp-open)", returned)
	}
	want := v1alpha1.LabelState + "!=resolved"
	if len(selectors) != 1 || !strings.Contains(selectors[0], want) || !strings.Contains(selectors[0], v1alpha1.LabelSource+"="+sourceName) {
		t.Errorf("count List selectors = %v, want source and %s", selectors, want)
	}
	if n := len(h.incidents()); n != 8 {
		t.Errorf("got %d incidents, want 8", n)
	}
}

// countingClient counts List calls and Get calls made through it.
func countingClient(h *harness, lists, gets *atomic.Int32) client.Client {
	return interceptor.NewClient(h.watch, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists.Add(1)
			return c.List(ctx, list, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if gets != nil {
				gets.Add(1)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// Once the limit refuses a new firing incident, the rest of the request's new
// firing alerts are refused without another count; everything else still runs.
func TestLimitCheckedOncePerRequest(t *testing.T) {
	h := newHarness(t, 2)
	h.mustPost(body(t, constructedAlert(t, "fp-a")))
	h.mustPost(body(t, constructedAlert(t, "fp-b")))
	before := h.get(nameOf("fp-a", startsDemo))

	alerts := []map[string]any{}
	for i := range 10 {
		alerts = append(alerts, constructedAlert(t, fmt.Sprintf("fp-new-%d", i)))
	}
	resolvedFirst := constructedAlert(t, "fp-resolved-first")
	resolvedFirst["status"], resolvedFirst["endsAt"] = "resolved", "2026-11-30T12:40:00Z"
	alerts = append(alerts, resolvedFirst, constructedAlert(t, "fp-a"))

	var lists atomic.Int32
	h.useClient(countingClient(h, &lists, nil))
	if code := h.post(body(t, alerts...)); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
	if got := lists.Load(); got > 1 {
		t.Errorf("count Lists = %d, want at most 1", got)
	}
	if got := testutil.ToFloat64(h.metrics.limitRefusals); got != 10 {
		t.Errorf("limit counter = %v, want 10", got)
	}
	for _, inc := range h.incidents() {
		if strings.HasPrefix(inc.Spec.Fingerprint, "fp-new-") {
			t.Errorf("%s stored past the limit", inc.Spec.Fingerprint)
		}
	}
	h.get(nameOf("fp-resolved-first", startsDemo))
	after := h.get(nameOf("fp-a", startsDemo))
	if !after.Spec.LastReceivedAt.After(before.Spec.LastReceivedAt.Time) {
		t.Errorf("repeat of fp-a not applied: lastReceivedAt %v -> %v", before.Spec.LastReceivedAt, after.Spec.LastReceivedAt)
	}
}

// Skip logging is bounded per request; the counters stay exact.
func TestSkipLogIsBoundedPerRequest(t *testing.T) {
	h := newHarness(t, 10)
	logged := captureLog(t)
	alerts := make([]map[string]any, 50)
	for i := range alerts {
		alerts[i] = constructedAlert(t, fmt.Sprintf("fp-%02d", i))
		labelsOf(alerts[i])["service"] = "other"
	}
	h.mustPost(body(t, alerts...))

	if got := testutil.ToFloat64(h.metrics.skipped.WithLabelValues(reasonUnknownService)); got != 50 {
		t.Errorf("skipped{unknown_service} = %v, want 50", got)
	}
	lines := strings.Count(logged.String(), "\n")
	if lines > maxDetailLogs+1 {
		t.Errorf("%d log lines for one request, want at most %d:\n%s", lines, maxDetailLogs+1, logged.String())
	}
	if !strings.Contains(logged.String(), `"skipped_unknown_service"=50`) {
		t.Errorf("no summary with the per-reason count:\n%s", logged.String())
	}
}

// When the request context ends, the remaining alerts are not processed and
// the request fails once.
func TestCancelledRequestStopsProcessing(t *testing.T) {
	h := newHarness(t, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var afterCancel atomic.Int32
	var cancelled atomic.Bool
	h.useClient(interceptor.NewClient(h.watch, interceptor.Funcs{
		Create: func(cctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if cancelled.Load() {
				afterCancel.Add(1)
			}
			err := c.Create(context.Background(), obj, opts...)
			cancel() // the client goes away after the first create
			cancelled.Store(true)
			return err
		},
		Get: func(cctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cancelled.Load() {
				afterCancel.Add(1)
			}
			return c.Get(cctx, key, obj, opts...)
		},
	}))
	alerts := make([]map[string]any, 5)
	for i := range alerts {
		alerts[i] = constructedAlert(t, fmt.Sprintf("fp-%d", i))
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/grafana/"+sourceName,
		strings.NewReader(string(body(t, alerts...)))).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.rec.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
	if n := len(h.incidents()); n != 1 {
		t.Errorf("got %d incidents, want 1 (only the one created before cancellation)", n)
	}
	if got := afterCancel.Load(); got != 0 {
		t.Errorf("%d API calls after cancellation, want 0", got)
	}
	if got := testutil.ToFloat64(h.metrics.writeFailures); got != 1 {
		t.Errorf("write-failure counter = %v, want 1", got)
	}
}

// The count fails closed: a firing incident without a state label still
// counts, and resolved ones are not read.
func TestLimitCountsFiringWithoutStateLabel(t *testing.T) {
	h := newHarness(t, 1)
	unlabelled := &v1alpha1.Incident{Spec: incident.New(incident.Identity{
		Source: sourceName, Cluster: "demo", Environment: "staging", AlertName: "X",
		Service: "demo-worker", Fingerprint: "fp-x", StartsAt: clockStart,
	}, incident.Observation{State: v1alpha1.StateFiring, ReceivedAt: clockStart})}
	unlabelled.Namespace, unlabelled.Name = h.ns, "inc-unlabelled"
	unlabelled.Labels = map[string]string{v1alpha1.LabelSource: sourceName}
	if err := h.c.Create(context.Background(), unlabelled); err != nil {
		t.Fatal(err)
	}
	res := constructedAlert(t, "fp-res")
	res["status"], res["endsAt"] = "resolved", "2026-11-30T12:40:00Z"
	h.mustPost(body(t, res))

	var mu sync.Mutex
	var returned []string
	h.useClient(interceptor.NewClient(h.watch, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			err := c.List(ctx, list, opts...)
			mu.Lock()
			defer mu.Unlock()
			for _, inc := range list.(*v1alpha1.IncidentList).Items {
				returned = append(returned, inc.Spec.Fingerprint)
			}
			return err
		},
	}))
	if code := h.post(body(t, constructedAlert(t, "fp-new"))); code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500: the unlabelled firing incident must count", code)
	}
	if !slices.Equal(returned, []string{"fp-x"}) {
		t.Errorf("count List returned %v, want only fp-x", returned)
	}
}

// Handling an existing incident repairs a missing or wrong state label, even
// when the delivery changes nothing in spec.
func TestStateLabelIsRepaired(t *testing.T) {
	cases := []struct {
		name, label string
		state       v1alpha1.IncidentState
		payload     string
	}{
		{"firing without label", "", v1alpha1.StateFiring, "firing"},
		{"resolved without label", "", v1alpha1.StateResolved, "resolved"},
		{"resolved labelled firing", "firing", v1alpha1.StateResolved, "resolved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 10)
			a := fixtureAlert(t, tc.payload)
			starts, _ := time.Parse(time.RFC3339, startsDemo)
			obs := incident.Observation{State: tc.state, ReceivedAt: clockStart.Add(time.Hour)}
			if tc.state == v1alpha1.StateResolved {
				obs.EndsAt, _ = time.Parse(time.RFC3339, a["endsAt"].(string))
			}
			// lastReceivedAt lies ahead of the harness clock, so the delivery
			// changes nothing in spec.
			inc := &v1alpha1.Incident{Spec: incident.New(incident.Identity{
				Source: sourceName, Cluster: "demo", Environment: "staging", AlertName: "OldestMessageAgeHigh",
				Service: "demo-worker", Fingerprint: fpDemo, StartsAt: starts,
				Labels: map[string]v1alpha1.LabelValue{"alertname": "OldestMessageAgeHigh", "service": "demo-worker", "shard": "s0"},
			}, obs)}
			inc.Namespace, inc.Name = h.ns, nameOf(fpDemo, startsDemo)
			inc.Labels = map[string]string{v1alpha1.LabelSource: sourceName, v1alpha1.LabelFingerprint: fpDemo}
			if tc.label != "" {
				inc.Labels[v1alpha1.LabelState] = tc.label
			}
			if err := h.c.Create(context.Background(), inc); err != nil {
				t.Fatal(err)
			}
			h.mustPost(fixture(t, tc.payload))

			got := h.get(inc.Name)
			if got.Labels[v1alpha1.LabelState] != string(tc.state) {
				t.Errorf("state label = %q, want %s", got.Labels[v1alpha1.LabelState], tc.state)
			}
			if !got.Spec.LastReceivedAt.Equal(&inc.Spec.LastReceivedAt) {
				t.Errorf("test setup: spec changed (lastReceivedAt %v -> %v)", inc.Spec.LastReceivedAt, got.Spec.LastReceivedAt)
			}
		})
	}
}

// encoding/json matches field names without regard to case, so a second key
// such as "Alerts" must not replace the alerts the body carries.
func TestConstructedAlertsKeyIsExact(t *testing.T) {
	for name, extra := range map[string]string{
		"Alerts null":  `"Alerts":null`,
		"ALERTS empty": `"ALERTS":[]`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 10)
			a, err := json.Marshal(constructedAlert(t, "fp-valid"))
			if err != nil {
				t.Fatal(err)
			}
			h.mustPost([]byte(`{"alerts":[` + string(a) + `],` + extra + `}`))

			items := h.incidents()
			if len(items) != 1 || items[0].Spec.Fingerprint != "fp-valid" {
				t.Fatalf("incidents = %+v, want only fp-valid", items)
			}
			if got := testutil.ToFloat64(h.metrics.received); got != 1 {
				t.Errorf("received counter = %v, want 1", got)
			}
		})
	}
}
