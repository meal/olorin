package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
	"github.com/meal/olorin/internal/receiver"
	"github.com/meal/olorin/internal/testenv"
)

const (
	sourceName = "grafana-staging"
	token      = "test-token"
	fpDemo     = "4171c96da1dfa8ae"
	startsDemo = "2026-11-30T12:30:30Z"
	startsLate = "2026-11-30T12:33:20Z"
	deadline   = 20 * time.Second
)

var clockStart = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// clock is a settable time source shared by the receiver and the controller.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// harness is one namespace on the shared API server with a receiver that
// stores deliveries and, on demand, a controller manager restricted to it.
type harness struct {
	t       *testing.T
	cfg     *rest.Config
	c       client.Client
	ns      string
	clock   *clock
	rec     *receiver.Receiver
	retain  time.Duration
	stopped func()
}

func newHarness(t *testing.T, retention time.Duration) *harness {
	t.Helper()
	_, restCfg, c := testenv.Start(t)
	h := &harness{t: t, cfg: restCfg, c: c, ns: testenv.Namespace(t, c), clock: &clock{t: clockStart}, retain: retention}

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Retention:        retention,
		MaxOpenIncidents: 50,
		Sources: []config.Source{{
			Name: sourceName, Type: "grafana", TokenFile: tokenFile,
			Cluster: "demo", Environment: "staging", ServiceLabel: "service",
			Services: []config.Service{{Name: "demo-worker", Namespace: "staging-demo"}}, StoredLabels: []string{"alertname", "service", "shard"},
		}},
	}
	h.rec = &receiver.Receiver{
		Client: c, Namespace: h.ns, Config: cfg, Now: h.clock.Now,
		Metrics: receiver.NewMetrics(prometheus.NewRegistry()),
	}
	t.Cleanup(func() {
		if h.stopped != nil {
			h.stopped()
		}
	})
	return h
}

// startController runs a manager limited to the test namespace and records how
// to stop it. Stopping waits for the manager to exit.
func (h *harness) startController() {
	h.t.Helper()
	if h.stopped != nil {
		h.t.Fatal("controller already running")
	}
	mgr, err := ctrl.NewManager(h.cfg, ctrl.Options{
		Scheme:                 h.c.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{h.ns: {}}},
		// Several managers in one test binary register the same controller name.
		Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	r := &IncidentReconciler{Client: mgr.GetClient(), Retention: h.retain, Now: h.clock.Now}
	if err := r.SetupWithManager(mgr); err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	h.stopped = func() {
		cancel()
		if err := <-done; err != nil {
			h.t.Errorf("manager: %v", err)
		}
		h.stopped = nil
	}
}

func (h *harness) stopController() {
	h.t.Helper()
	if h.stopped == nil {
		h.t.Fatal("controller not running")
	}
	h.stopped()
}

func (h *harness) watchClient() client.WithWatch {
	h.t.Helper()
	w, err := client.NewWithWatch(h.cfg, client.Options{Scheme: h.c.Scheme()})
	if err != nil {
		h.t.Fatal(err)
	}
	return w
}

func (h *harness) post(body []byte) int {
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/grafana/"+sourceName, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.rec.ServeHTTP(w, req)
	return w.Code
}

func (h *harness) mustPost(body []byte) {
	h.t.Helper()
	if code := h.post(body); code != http.StatusOK {
		h.t.Fatalf("POST status = %d, want 200", code)
	}
}

func (h *harness) get(name string) (v1alpha1.Incident, error) {
	var inc v1alpha1.Incident
	err := h.c.Get(context.Background(), client.ObjectKey{Namespace: h.ns, Name: name}, &inc)
	return inc, err
}

func (h *harness) list() []v1alpha1.Incident {
	h.t.Helper()
	var l v1alpha1.IncidentList
	if err := h.c.List(context.Background(), &l, client.InNamespace(h.ns)); err != nil {
		h.t.Fatal(err)
	}
	return l.Items
}

// eventually polls until check returns "" or the deadline passes.
func eventually(t *testing.T, what string, check func() string) {
	t.Helper()
	end := time.Now().Add(deadline)
	var last string
	for time.Now().Before(end) {
		if last = check(); last == "" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: %s", what, last)
}

// awaitPhase waits for the named incident to reach phase.
func (h *harness) awaitPhase(name string, phase v1alpha1.IncidentPhase) v1alpha1.Incident {
	h.t.Helper()
	var got v1alpha1.Incident
	eventually(h.t, "incident "+name, func() string {
		inc, err := h.get(name)
		if err != nil {
			return err.Error()
		}
		got = inc
		if inc.Status.Phase != phase {
			return "phase = " + string(inc.Status.Phase) + ", want " + string(phase)
		}
		return ""
	})
	return got
}

func (h *harness) awaitGone(name string) {
	h.t.Helper()
	eventually(h.t, "incident "+name+" deleted", func() string {
		if _, err := h.get(name); err == nil {
			return "still exists"
		}
		return ""
	})
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "grafana", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// constructedFiring is a firing alert for the demo service with the given
// fingerprint and start time, built from the captured firing payload.
func constructedFiring(t *testing.T, fingerprint, startsAt string) []byte {
	t.Helper()
	var p struct {
		Alerts []map[string]any `json:"alerts"`
	}
	if err := json.Unmarshal(fixture(t, "firing"), &p); err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	a["fingerprint"] = fingerprint
	a["startsAt"] = startsAt
	b, err := json.Marshal(map[string]any{"alerts": []map[string]any{a}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func nameOf(fingerprint, startsAt string) string {
	ts, err := time.Parse(time.RFC3339, startsAt)
	if err != nil {
		panic(err)
	}
	return incident.Name(sourceName, fingerprint, ts)
}

func condition(t *testing.T, inc v1alpha1.Incident, typ string) (status string) {
	t.Helper()
	c := meta.FindStatusCondition(inc.Status.Conditions, typ)
	if c == nil {
		t.Fatalf("%s: condition %s missing", inc.Name, typ)
	}
	if c.Reason == "" || c.Message == "" {
		t.Errorf("%s: condition %s has empty reason or message: %+v", inc.Name, typ, c)
	}
	return string(c.Status)
}

func TestPhaseFollowsSpec(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()
	name := nameOf(fpDemo, startsDemo)

	h.mustPost(fixture(t, "firing"))
	inc := h.awaitPhase(name, v1alpha1.PhaseFiring)
	if got := condition(t, inc, v1alpha1.ConditionResolved); got != "False" {
		t.Errorf("Resolved = %s, want False", got)
	}
	if got := condition(t, inc, v1alpha1.ConditionSuperseded); got != "False" {
		t.Errorf("Superseded = %s, want False", got)
	}
	if inc.Status.ObservedGeneration != inc.Generation {
		t.Errorf("observedGeneration = %d, generation = %d", inc.Status.ObservedGeneration, inc.Generation)
	}

	h.clock.Advance(time.Minute)
	h.mustPost(fixture(t, "resolved"))
	inc = h.awaitPhase(name, v1alpha1.PhaseResolved)
	if got := condition(t, inc, v1alpha1.ConditionResolved); got != "True" {
		t.Errorf("Resolved = %s, want True", got)
	}
	if got := condition(t, inc, v1alpha1.ConditionSuperseded); got != "False" {
		t.Errorf("Superseded = %s, want False", got)
	}
	if inc.Generation < 2 || inc.Status.ObservedGeneration != inc.Generation {
		t.Errorf("observedGeneration = %d, generation = %d", inc.Status.ObservedGeneration, inc.Generation)
	}
}

func TestSupersededByLaterEpisode(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()
	first, second := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)

	h.mustPost(fixture(t, "firing"))
	h.awaitPhase(first, v1alpha1.PhaseFiring)
	h.mustPost(fixture(t, "refire"))

	inc := h.awaitPhase(first, v1alpha1.PhaseSuperseded)
	if got := condition(t, inc, v1alpha1.ConditionSuperseded); got != "True" {
		t.Errorf("Superseded = %s, want True", got)
	}
	if got := condition(t, inc, v1alpha1.ConditionResolved); got != "False" {
		t.Errorf("Resolved = %s, want False", got)
	}
	h.awaitPhase(second, v1alpha1.PhaseFiring)
}

func TestLateFiringOfOlderEpisodeIsSuperseded(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()
	first, second := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)

	h.mustPost(fixture(t, "refire"))
	h.awaitPhase(second, v1alpha1.PhaseFiring)
	h.mustPost(fixture(t, "firing"))

	h.awaitPhase(first, v1alpha1.PhaseSuperseded)
	h.awaitPhase(second, v1alpha1.PhaseFiring)
}

func TestResolutionAfterSupersededWins(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()
	first, second := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)

	h.mustPost(fixture(t, "refire"))
	h.mustPost(fixture(t, "firing"))
	h.awaitPhase(first, v1alpha1.PhaseSuperseded)

	h.mustPost(fixture(t, "resolved"))
	inc := h.awaitPhase(first, v1alpha1.PhaseResolved)
	if got := condition(t, inc, v1alpha1.ConditionResolved); got != "True" {
		t.Errorf("Resolved = %s, want True", got)
	}
	if got := condition(t, inc, v1alpha1.ConditionSuperseded); got != "False" {
		t.Errorf("Superseded = %s, want False", got)
	}
	h.awaitPhase(second, v1alpha1.PhaseFiring)
}

func TestOtherSeriesDoNotSupersede(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()

	h.mustPost(fixture(t, "truncated-firing"))
	items := h.list()
	if len(items) != 2 {
		t.Fatalf("got %d incidents, want 2", len(items))
	}
	for _, inc := range items {
		h.awaitPhase(inc.Name, v1alpha1.PhaseFiring)
	}
	// Both stay firing: give a wrongly triggered supersession time to show.
	time.Sleep(time.Second)
	for _, inc := range h.list() {
		if inc.Status.Phase != v1alpha1.PhaseFiring {
			t.Errorf("%s: phase = %s, want Firing", inc.Name, inc.Status.Phase)
		}
	}
}

func TestRetentionDeletesTerminalIncidents(t *testing.T) {
	h := newHarness(t, 2*time.Second)
	h.startController()
	const fpOther = "aaaa1111bbbb2222"

	// fpDemo: first episode resolved, second still firing.
	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "resolved"))
	h.mustPost(fixture(t, "refire"))
	// fpOther: first episode superseded, second still firing.
	h.mustPost(constructedFiring(t, fpOther, startsDemo))
	h.mustPost(constructedFiring(t, fpOther, startsLate))

	resolved, firingA := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)
	superseded, firingB := nameOf(fpOther, startsDemo), nameOf(fpOther, startsLate)
	h.awaitPhase(resolved, v1alpha1.PhaseResolved)
	h.awaitPhase(superseded, v1alpha1.PhaseSuperseded)
	h.awaitPhase(firingA, v1alpha1.PhaseFiring)
	h.awaitPhase(firingB, v1alpha1.PhaseFiring)

	// The injected clock has not moved, so nothing is old enough yet.
	time.Sleep(2500 * time.Millisecond)
	if n := len(h.list()); n != 4 {
		t.Fatalf("%d incidents before retention elapsed, want 4", n)
	}

	h.clock.Advance(3 * time.Second)
	h.awaitGone(resolved)
	h.awaitGone(superseded)
	time.Sleep(time.Second)
	for _, name := range []string{firingA, firingB} {
		if inc, err := h.get(name); err != nil || inc.Status.Phase != v1alpha1.PhaseFiring {
			t.Errorf("%s: err=%v phase=%s, want it kept and Firing", name, err, inc.Status.Phase)
		}
	}
}

func TestRestartMidSequence(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()
	first, second := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)

	h.mustPost(fixture(t, "firing"))
	h.awaitPhase(first, v1alpha1.PhaseFiring)
	h.stopController()

	h.clock.Advance(time.Minute)
	h.mustPost(fixture(t, "firing-repeat"))
	h.mustPost(fixture(t, "resolved"))
	h.mustPost(fixture(t, "refire"))
	h.startController()

	h.awaitPhase(first, v1alpha1.PhaseResolved)
	h.awaitPhase(second, v1alpha1.PhaseFiring)
	if n := len(h.list()); n != 2 {
		t.Errorf("got %d incidents, want exactly 2", n)
	}
}

func TestStoredWhileControllerDown(t *testing.T) {
	h := newHarness(t, time.Hour)
	name := nameOf(fpDemo, startsDemo)

	if code := h.post(fixture(t, "firing")); code != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", code)
	}
	inc, err := h.get(name)
	if err != nil {
		t.Fatalf("incident not stored: %v", err)
	}
	if inc.Status.Phase != "" {
		t.Fatalf("phase = %q with no controller running, want empty", inc.Status.Phase)
	}

	h.startController()
	h.awaitPhase(name, v1alpha1.PhaseFiring)
}

func TestNoStatusChurn(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()
	first, second := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)

	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "refire"))
	h.awaitPhase(first, v1alpha1.PhaseSuperseded)
	h.awaitPhase(second, v1alpha1.PhaseFiring)

	// Let any reconcile queued by the last status write run before sampling.
	time.Sleep(500 * time.Millisecond)
	before := map[string]string{}
	for _, inc := range h.list() {
		before[inc.Name] = inc.ResourceVersion
	}
	end := time.Now().Add(2 * time.Second)
	for time.Now().Before(end) {
		for _, inc := range h.list() {
			if inc.ResourceVersion != before[inc.Name] {
				t.Fatalf("%s: resourceVersion changed %s -> %s with nothing to do", inc.Name, before[inc.Name], inc.ResourceVersion)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestDeleteUsesPrecondition checks that a reconcile working from a stale copy
// does not delete an incident that changed in the meantime.
func TestDeleteUsesPrecondition(t *testing.T) {
	h := newHarness(t, time.Second)
	name := nameOf(fpDemo, startsDemo)
	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "resolved"))

	// A reconciler whose reads are stale: it sees the incident as it was when
	// it was resolved, but the stored object has since been modified.
	r := &IncidentReconciler{Client: h.c, Retention: time.Second, Now: h.clock.Now}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: h.ns, Name: name}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	stale, err := h.get(name)
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Minute)
	h.mustPost(fixture(t, "resolved")) // repeat delivery bumps lastReceivedAt
	r.Client = interceptor.NewClient(h.watchClient(), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if inc, ok := obj.(*v1alpha1.Incident); ok && key.Name == stale.Name {
				stale.DeepCopyInto(inc)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	current, err := h.get(name)
	if err != nil {
		t.Fatal(err)
	}
	if current.ResourceVersion == stale.ResourceVersion {
		t.Fatal("test setup: the repeat delivery did not change the stored object")
	}
	// Whatever the reconcile returns, it must not delete.
	_, _ = r.Reconcile(context.Background(), req)
	if _, err := h.get(name); err != nil {
		t.Fatalf("incident deleted from stale data: %v", err)
	}
}

// holdsPhase fails the test if the incident reports any other phase at any
// poll during the window.
func (h *harness) holdsPhase(name string, phase v1alpha1.IncidentPhase, window time.Duration) {
	h.t.Helper()
	end := time.Now().Add(window)
	for time.Now().Before(end) {
		inc, err := h.get(name)
		if err != nil {
			h.t.Fatalf("%s: %v", name, err)
		}
		if inc.Status.Phase != phase {
			h.t.Fatalf("%s: phase = %q, want %s throughout", name, inc.Status.Phase, phase)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSupersededIsFinal(t *testing.T) {
	h := newHarness(t, 2*time.Second)
	h.startController()
	older, later := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)

	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "refire"))
	h.awaitPhase(older, v1alpha1.PhaseSuperseded)
	h.awaitPhase(later, v1alpha1.PhaseFiring)

	// The later episode disappears; the older one must stay Superseded, also
	// across a controller restart.
	inc, err := h.get(later)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.c.Delete(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	h.awaitGone(later)
	h.holdsPhase(older, v1alpha1.PhaseSuperseded, 1500*time.Millisecond)

	h.stopController()
	h.startController()
	h.holdsPhase(older, v1alpha1.PhaseSuperseded, 1500*time.Millisecond)

	// Retention still counts from the original transition.
	h.clock.Advance(3 * time.Second)
	h.awaitGone(older)
}

// A resolution delivered after supersession still wins, even with no later
// episode left.
func TestResolvedBeatsStickySuperseded(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.startController()
	older, later := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsLate)

	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "refire"))
	h.awaitPhase(older, v1alpha1.PhaseSuperseded)
	inc, err := h.get(later)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.c.Delete(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	h.awaitGone(later)

	h.mustPost(fixture(t, "resolved"))
	h.awaitPhase(older, v1alpha1.PhaseResolved)
}

// The mapper enqueues the object itself and only the siblings that are not
// resolved: a resolved incident's phase does not depend on its series.
func TestSiblingsSkipsResolvedEpisodes(t *testing.T) {
	h := newHarness(t, time.Hour)
	const startsMid = "2026-11-30T12:31:40Z"
	h.mustPost(fixture(t, "firing"))
	h.mustPost(fixture(t, "resolved"))
	h.mustPost(constructedFiring(t, fpDemo, startsMid))
	h.mustPost(fixture(t, "refire"))
	resolved, mid, late := nameOf(fpDemo, startsDemo), nameOf(fpDemo, startsMid), nameOf(fpDemo, startsLate)

	r := &IncidentReconciler{Client: h.c, Retention: time.Hour, Now: h.clock.Now}
	names := func(of string) []string {
		inc, err := h.get(of)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, req := range r.siblings(context.Background(), &inc) {
			out = append(out, req.Name)
		}
		slices.Sort(out)
		return out
	}
	sorted := func(s ...string) []string { slices.Sort(s); return s }

	if got, want := names(late), sorted(late, mid); !slices.Equal(got, want) {
		t.Errorf("siblings of the latest episode = %v, want %v (no resolved sibling)", got, want)
	}
	if got, want := names(resolved), sorted(resolved, mid, late); !slices.Equal(got, want) {
		t.Errorf("siblings of the resolved episode = %v, want %v (itself and the open ones)", got, want)
	}
}

// Updates fan out only when the spec changed (generation); a status write does
// not. Creates and deletes always do.
func TestSeriesEventsFilter(t *testing.T) {
	p := seriesEvents()
	obj := func(gen int64, phase v1alpha1.IncidentPhase) *v1alpha1.Incident {
		inc := &v1alpha1.Incident{}
		inc.Name, inc.Generation, inc.Status.Phase = "inc-x", gen, phase
		return inc
	}
	if p.Update(event.UpdateEvent{ObjectOld: obj(1, ""), ObjectNew: obj(1, v1alpha1.PhaseFiring)}) {
		t.Error("a status-only update passes the filter")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: obj(1, v1alpha1.PhaseFiring), ObjectNew: obj(2, v1alpha1.PhaseFiring)}) {
		t.Error("a spec update (new generation) is filtered out")
	}
	if !p.Create(event.CreateEvent{Object: obj(1, "")}) {
		t.Error("a create is filtered out")
	}
	if !p.Delete(event.DeleteEvent{Object: obj(1, v1alpha1.PhaseFiring)}) {
		t.Error("a delete is filtered out")
	}
}
