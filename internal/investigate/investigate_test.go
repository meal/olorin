package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/collect/logs"
	"github.com/meal/olorin/internal/collect/prom"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/controller"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
	"github.com/meal/olorin/internal/testenv"
)

const (
	sourceName = "grafana-staging"
	alertName  = "OldestMessageAgeHigh"
	deadline   = 20 * time.Second
)

var clockStart = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// healthy are values under which every condition of the test playbook holds.
var healthy = map[string]float64{
	"queue.oldest_message_age":              240,
	"queue.oldest_message_age_window_start": 30,
	"queue.enqueue_rate":                    1e6,
	"queue.dequeue_rate":                    12.5,
	"worker.ready_replicas":                 2,
	"worker.busy_ratio":                     0.97,
	"database.connection_wait_p95":          12,
	"database.connection_headroom":          8,
}

// playbookOrder is the test playbook's evidence list.
var playbookOrder = []string{
	"queue.oldest_message_age", "queue.oldest_message_age_window_start", "queue.enqueue_rate",
	"queue.dequeue_rate", "worker.ready_replicas", "worker.busy_ratio",
	"database.connection_wait_p95", "database.connection_headroom",
}

// clock is a settable time source.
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

// flight counts the source calls in progress across stubs. Queries of one
// investigation run one after another, so it counts investigations too.
type flight struct {
	mu       sync.Mutex
	now, max int
}

func (f *flight) enter() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now++
	f.max = max(f.max, f.now)
}

func (f *flight) leave() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now--
}

func (f *flight) get() (now, most int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now, f.max
}

// stub is a test double for a live source. It answers from values; a query
// without a value is missing. With class set every query fails with it;
// classes fails single queries. With delay set every call answers that much
// later. With gate set every call waits until the gate is closed or its
// context ends (a timeout). A query with rows answers with that table.
type stub struct {
	name   string
	values map[string]float64
	rows   map[string][]evidence.Row
	class  string
	// classes fails the queries it names with their class.
	classes map[string]string
	// detail is the error text of every failure, as a real source sets it.
	detail string
	gate   chan struct{}
	delay  time.Duration
	flight *flight

	mu      sync.Mutex
	calls   int
	targets []evidence.Target
}

func (s *stub) Collect(ctx context.Context, q evidence.Query, t evidence.Target, w evidence.Window) evidence.Evidence {
	s.mu.Lock()
	s.calls++
	s.targets = append(s.targets, t)
	s.mu.Unlock()
	if s.flight != nil {
		s.flight.enter()
		defer s.flight.leave()
	}
	ev := evidence.Evidence{Source: s.name, QueryID: q.ID, Unit: q.Unit, Start: w.Start, End: w.End}
	if s.delay > 0 {
		time.Sleep(s.delay) // answers late whatever its context says
	}
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			ev.State, ev.ErrorClass = evidence.StateError, evidence.ClassTimeout
			return ev
		}
	}
	if class := s.classes[q.ID]; class != "" {
		ev.State, ev.ErrorClass, ev.Detail = evidence.StateError, class, s.detail
		return ev
	}
	if s.class != "" {
		ev.State, ev.ErrorClass, ev.Detail = evidence.StateError, s.class, s.detail
		return ev
	}
	// Under the lock: a test may change the answers between two runs.
	s.mu.Lock()
	rows, table := s.rows[q.ID]
	v, ok := s.values[q.ID]
	s.mu.Unlock()
	if table {
		ev.State, ev.Rows, ev.ObservedAt = evidence.StateAvailable, rows, w.End.Add(-30*time.Second)
		return ev
	}
	if !ok {
		ev.State = evidence.StateMissing
		return ev
	}
	ev.State, ev.Value, ev.ObservedAt = evidence.StateAvailable, v, w.End.Add(-30*time.Second)
	return ev
}

func (s *stub) firstTarget() evidence.Target {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.targets[0]
}

func (s *stub) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// harness is one namespace on the shared API server and, on demand, a
// manager running the lifecycle controller and the investigation controller.
type harness struct {
	t        *testing.T
	rest     *rest.Config
	c        client.Client
	ns       string
	clock    *clock
	cfg      *config.Config
	know     *Knowledge
	prom     *stub
	kube     *stub
	timeline func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error)
	// incidents and logs are the investigation controller's incident-store
	// source and log reader; nil leaves them out.
	incidents func(*v1alpha1.Incident) evidence.LiveSource
	logs      func(context.Context, evidence.Target) []logs.Excerpt
	deadline  time.Duration
	// queryTimeout is the investigation controller's per-query timeout.
	queryTimeout time.Duration
	// prometheus replaces the Prometheus stub when set.
	prometheus evidence.LiveSource
	// client wraps the investigation controller's client when set.
	client  func(client.WithWatch) client.Client
	reg     *prometheus.Registry
	metrics *Metrics
	// awaited holds the incidents await has seen investigated since start.
	awaited map[string]bool
	stopped func()
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	_, restCfg, c := testenv.Start(t)
	know, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, rest: restCfg, c: c, ns: testenv.Namespace(t, c), clock: &clock{t: clockStart},
		cfg:  newHarnessConfig(),
		know: know,
		prom: &stub{name: evidence.SourcePrometheus, values: healthy},
		kube: &stub{name: evidence.SourceKubernetes, values: healthy},
	}
	t.Cleanup(func() {
		if h.stopped != nil {
			h.stopped()
		}
	})
	return h
}

// newHarnessConfig is the test configuration: one source whose service
// demo-worker runs in staging-demo.
func newHarnessConfig() *config.Config {
	return &config.Config{
		Retention:        time.Hour,
		MaxOpenIncidents: 50,
		Sources: []config.Source{{
			Name: sourceName, Type: "grafana", TokenFile: "unused",
			Cluster: "demo", Environment: "staging", ServiceLabel: "service",
			Services: []config.Service{{Name: "demo-worker", Namespace: "staging-demo", Deployment: "demo-worker"}},
		}},
	}
}

func (h *harness) watchClient() client.WithWatch {
	h.t.Helper()
	w, err := client.NewWithWatch(h.rest, client.Options{Scheme: h.c.Scheme()})
	if err != nil {
		h.t.Fatal(err)
	}
	return w
}

// start runs a manager limited to the test namespace with both controllers.
func (h *harness) start() {
	h.t.Helper()
	if h.stopped != nil {
		h.t.Fatal("manager already running")
	}
	mgr, err := ctrl.NewManager(h.rest, ctrl.Options{
		Scheme:                 h.c.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{h.ns: {}}},
		// Several managers in one test binary register the same controller names.
		Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	lifecycle := &controller.IncidentReconciler{Client: mgr.GetClient(), Retention: time.Hour, Now: h.clock.Now}
	if err := lifecycle.SetupWithManager(mgr); err != nil {
		h.t.Fatal(err)
	}
	h.reg = prometheus.NewRegistry()
	h.metrics = NewMetrics(h.reg)
	h.awaited = map[string]bool{}
	sources := map[string]evidence.LiveSource{evidence.SourcePrometheus: h.prom, evidence.SourceKubernetes: h.kube}
	if h.prometheus != nil {
		sources[evidence.SourcePrometheus] = h.prometheus
	}
	r := &Reconciler{
		Client: mgr.GetClient(), Config: h.cfg, Knowledge: h.know, Sources: sources,
		Timeline: h.timeline, Now: h.clock.Now, Deadline: h.deadline, Metrics: h.metrics,
		Incidents: h.incidents, Logs: h.logs,
		queryTimeout: h.queryTimeout,
	}
	if h.client != nil {
		r.Client = h.client(h.watchClient())
	}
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

// create stores a firing Incident that started ten minutes before the clock.
func (h *harness) create(name string, mutate ...func(*v1alpha1.Incident)) *v1alpha1.Incident {
	h.t.Helper()
	starts := metav1.NewTime(h.clock.Now().Add(-10 * time.Minute))
	received := metav1.NewTime(h.clock.Now())
	inc := &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: h.ns, Name: name,
			Labels: map[string]string{v1alpha1.LabelSource: sourceName, v1alpha1.LabelFingerprint: name},
		},
		Spec: v1alpha1.IncidentSpec{
			Source: sourceName, Cluster: "demo", Environment: "staging",
			AlertName: alertName, Service: "demo-worker", Fingerprint: name,
			StartsAt: starts, State: v1alpha1.StateFiring,
			FirstReceivedAt: received, LastReceivedAt: received,
		},
	}
	for _, m := range mutate {
		m(inc)
	}
	if err := h.c.Create(context.Background(), inc); err != nil {
		h.t.Fatal(err)
	}
	return inc
}

func (h *harness) get(name string) v1alpha1.Incident {
	h.t.Helper()
	var inc v1alpha1.Incident
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: h.ns, Name: name}, &inc); err != nil {
		h.t.Fatal(err)
	}
	return inc
}

// updateSpec applies change to the stored spec, retrying on conflicts.
func (h *harness) updateSpec(name string, change func(*v1alpha1.IncidentSpec)) {
	h.t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var inc v1alpha1.Incident
		if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: h.ns, Name: name}, &inc); err != nil {
			return err
		}
		change(&inc.Spec)
		return h.c.Update(context.Background(), &inc)
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) resolve(name string) {
	h.updateSpec(name, func(s *v1alpha1.IncidentSpec) {
		end := metav1.NewTime(h.clock.Now())
		s.State, s.EndsAt = v1alpha1.StateResolved, &end
	})
}

// setStatus writes status through the status subresource.
func (h *harness) setStatus(name string, change func(*v1alpha1.IncidentStatus)) {
	h.t.Helper()
	inc := h.get(name)
	change(&inc.Status)
	if err := h.c.Status().Update(context.Background(), &inc); err != nil {
		h.t.Fatal(err)
	}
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
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s: %s", what, last)
}

// await waits for the named incident's investigation and for the metrics of
// every investigation awaited so far, which move just after the write.
func (h *harness) await(name string) v1alpha1.Incident {
	h.t.Helper()
	var got v1alpha1.Incident
	eventually(h.t, "investigation of "+name, func() string {
		got = h.get(name)
		if got.Status.Investigation == nil {
			return "no investigation"
		}
		return ""
	})
	h.awaited[name] = true
	eventually(h.t, "metrics of "+name, func() string {
		if w := h.written(); w < float64(len(h.awaited)) {
			return fmt.Sprintf("%v investigations counted, want %d", w, len(h.awaited))
		}
		return ""
	})
	return got
}

// written is the number of investigations the metrics count.
func (h *harness) written() float64 {
	total := 0.0
	for _, o := range []v1alpha1.InvestigationOutcome{v1alpha1.OutcomeComplete, v1alpha1.OutcomePartial, v1alpha1.OutcomeNoProcedure, v1alpha1.OutcomeNoTarget} {
		total += testutil.ToFloat64(h.metrics.investigations.WithLabelValues(string(o)))
	}
	return total
}

// quiet fails the test if the named incident gets an investigation within d.
func (h *harness) quiet(name string, d time.Duration) {
	h.t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if inc := h.get(name); inc.Status.Investigation != nil {
			h.t.Fatalf("%s: unexpected investigation %+v", name, inc.Status.Investigation)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func sameSecond(a, b time.Time) bool { return a.Truncate(time.Second).Equal(b.Truncate(time.Second)) }

func ids(recs []v1alpha1.EvidenceRecord) (ids, queries []string) {
	for _, r := range recs {
		ids, queries = append(ids, r.ID), append(queries, r.QueryID)
	}
	return ids, queries
}

func recordFor(t *testing.T, inv *v1alpha1.Investigation, queryID string) v1alpha1.EvidenceRecord {
	t.Helper()
	for _, r := range inv.Evidence {
		if r.QueryID == queryID {
			return r
		}
	}
	t.Fatalf("no evidence record for %s", queryID)
	return v1alpha1.EvidenceRecord{}
}

func TestInvestigatesOnce(t *testing.T) {
	h := newHarness(t)
	h.start()
	created := h.create("inc-once")
	inc := h.await("inc-once")
	inv := inc.Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeComplete {
		t.Errorf("outcome = %s, want Complete", inv.Outcome)
	}
	gotIDs, gotQueries := ids(inv.Evidence)
	wantIDs := []string{"E1", "E2", "E3", "E4", "E5", "E6", "E7", "E8"}
	if !slices.Equal(gotIDs, wantIDs) || !slices.Equal(gotQueries, playbookOrder) {
		t.Errorf("evidence = %v %v, want %v %v", gotIDs, gotQueries, wantIDs, playbookOrder)
	}
	want := Window(created.Spec.StartsAt.Time, clockStart)
	if inv.Window == nil || !sameSecond(inv.Window.Start.Time, want.Start) || !sameSecond(inv.Window.End.Time, want.End) {
		t.Errorf("window = %+v, want %+v", inv.Window, want)
	}
	if !want.Start.Equal(clockStart.Add(-25 * time.Minute)) {
		t.Errorf("test setup: window start %v", want.Start)
	}
	if !sameSecond(inv.StartedAt.Time, clockStart) || !sameSecond(inv.CompletedAt.Time, clockStart) {
		t.Errorf("startedAt/completedAt = %v/%v, want %v", inv.StartedAt, inv.CompletedAt, clockStart)
	}
	if inv.Target == nil || *inv.Target != (v1alpha1.InvestigationTarget{Namespace: "staging-demo", Deployment: "demo-worker"}) {
		t.Errorf("target = %+v", inv.Target)
	}
	pb := h.know.Playbooks[0]
	if inv.Playbook == nil || *inv.Playbook != (v1alpha1.PlaybookRef{ID: "test.worker-capacity", Version: 1, Revision: pb.Revision}) {
		t.Errorf("playbook = %+v, want revision %s", inv.Playbook, pb.Revision)
	}
	if inv.CatalogRevision != h.know.Catalog.Revision() || inv.CatalogRevision == "" {
		t.Errorf("catalogRevision = %q, want %q", inv.CatalogRevision, h.know.Catalog.Revision())
	}
	d := inv.Decision
	if d == nil || d.Kind != "action" || d.ActionID != "test.scale-worker" || d.QueryID != "" || d.FailedCondition != "" || len(d.Missing) != 0 {
		t.Fatalf("decision = %+v, want action test.scale-worker", d)
	}
	if d.Hypothesis != pb.Hypothesis {
		t.Errorf("hypothesis = %q, want %q", d.Hypothesis, pb.Hypothesis)
	}
	for _, r := range inv.Evidence {
		wantValue := strconv.FormatFloat(healthy[r.QueryID], 'g', -1, 64)
		wantSource := evidence.SourcePrometheus
		if r.QueryID == "worker.ready_replicas" {
			wantSource = evidence.SourceKubernetes
		}
		if r.State != "available" || r.Value != wantValue || r.Source != wantSource || r.ErrorClass != "" {
			t.Errorf("%s: %+v, want available %s from %s", r.ID, r, wantValue, wantSource)
		}
		if r.ObservedAt == nil || !sameSecond(r.ObservedAt.Time, clockStart.Add(-30*time.Second)) {
			t.Errorf("%s: observedAt = %v", r.ID, r.ObservedAt)
		}
	}
	if r := recordFor(t, inv, "queue.enqueue_rate"); r.Value != "1e+06" || r.Unit != "msg/s" {
		t.Errorf("enqueue rate = %+v, want 1e+06 msg/s", r)
	}
	if got := h.prom.firstTarget(); got != (evidence.Target{Namespace: "staging-demo", Service: "demo-worker", Deployment: "demo-worker"}) {
		t.Errorf("source target = %+v", got)
	}
	// The harness configures no event list, so no event was read.
	if inv.TimelineState != v1alpha1.TimelineUnavailable || inv.Timeline != nil {
		t.Errorf("timeline %+v, state %q; want none, Unavailable", inv.Timeline, inv.TimelineState)
	}
	if got := testutil.ToFloat64(h.metrics.eventListFailures); got != 0 {
		t.Errorf("event list failures = %v, want 0 (no list was attempted)", got)
	}

	// A repeat delivery changes the spec; the investigation is not run again.
	promCalls, kubeCalls := h.prom.callCount(), h.kube.callCount()
	if promCalls != 7 || kubeCalls != 1 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want 7 and 1", promCalls, kubeCalls)
	}
	h.clock.Advance(time.Minute)
	h.updateSpec("inc-once", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(h.clock.Now()) })
	eventually(t, "lifecycle controller saw the spec change", func() string {
		if got := h.get("inc-once"); got.Status.ObservedGeneration != got.Generation {
			return "not yet"
		}
		return ""
	})
	time.Sleep(time.Second)
	if p, k := h.prom.callCount(), h.kube.callCount(); p != promCalls || k != kubeCalls {
		t.Errorf("calls after spec change: prometheus %d, kubernetes %d; want %d and %d", p, k, promCalls, kubeCalls)
	}
	if after := h.get("inc-once").Status.Investigation; !after.StartedAt.Equal(&inv.StartedAt) {
		t.Errorf("investigation rewritten: startedAt %v, was %v", after.StartedAt, inv.StartedAt)
	}
}

func TestPartial(t *testing.T) {
	h := newHarness(t)
	h.prom.class = evidence.ClassUnreachable
	h.start()
	h.create("inc-partial")
	inv := h.await("inc-partial").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomePartial {
		t.Errorf("outcome = %s, want Partial", inv.Outcome)
	}
	var failed []string
	for _, r := range inv.Evidence {
		if r.Source == evidence.SourceKubernetes {
			if r.State != "available" || r.Value != "2" {
				t.Errorf("%s: %+v, want available 2", r.ID, r)
			}
			continue
		}
		// The first Prometheus query fails; the others are not sent.
		want := evidence.ClassNotAttempted
		if len(failed) == 0 {
			want = evidence.ClassUnreachable
		}
		failed = append(failed, r.ID)
		if r.State != "error" || r.ErrorClass != want || r.Value != "" || r.ObservedAt != nil {
			t.Errorf("%s: %+v, want error %s without value", r.ID, r, want)
		}
	}
	d := inv.Decision
	if d == nil || d.Kind != "query" || d.ActionID != "" || d.QueryID != "queue.oldest_message_age" {
		t.Fatalf("decision = %+v, want query queue.oldest_message_age", d)
	}
	if !slices.Equal(d.Missing, failed) || len(failed) != 7 {
		t.Errorf("missing = %v, want %v", d.Missing, failed)
	}
	if d.Hypothesis != playbook.HypothesisInsufficient {
		t.Errorf("hypothesis = %q", d.Hypothesis)
	}
}

func TestConditionFails(t *testing.T) {
	h := newHarness(t)
	values := maps.Clone(healthy)
	values["database.connection_wait_p95"] = 480
	h.prom.values = values
	h.start()
	h.create("inc-wait")
	inv := h.await("inc-wait").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeComplete {
		t.Errorf("outcome = %s, want Complete", inv.Outcome)
	}
	d := inv.Decision
	want := v1alpha1.DecisionRecord{
		Kind: "query", QueryID: "database.pool_connections_by_client",
		Hypothesis:      "Workers are waiting for database connections; adding workers would add contention.",
		FailedCondition: "database.connection_wait_p95",
	}
	if d == nil || d.Kind != want.Kind || d.QueryID != want.QueryID || d.Hypothesis != want.Hypothesis ||
		d.FailedCondition != want.FailedCondition || d.ActionID != "" || len(d.Missing) != 0 {
		t.Errorf("decision = %+v, want %+v", d, want)
	}
}

func TestSkips(t *testing.T) {
	h := newHarness(t)
	// Status is written before any controller runs, so the create events see it.
	h.create("inc-resolved", func(inc *v1alpha1.Incident) { inc.Spec.State = v1alpha1.StateResolved })
	h.create("inc-superseded")
	h.setStatus("inc-superseded", func(s *v1alpha1.IncidentStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionTrue, Reason: "LaterEpisode", Message: "test",
		})
	})
	h.create("inc-done")
	existing := &v1alpha1.Investigation{
		Outcome: v1alpha1.OutcomeNoProcedure, StartedAt: metav1.NewTime(clockStart), CompletedAt: metav1.NewTime(clockStart),
	}
	h.setStatus("inc-done", func(s *v1alpha1.IncidentStatus) { s.Investigation = existing })

	h.start()
	// A control incident shows the controller is running.
	h.create("inc-control")
	h.await("inc-control")
	for _, name := range []string{"inc-resolved", "inc-superseded"} {
		h.quiet(name, 500*time.Millisecond)
	}
	if got := h.get("inc-done").Status.Investigation; got.Outcome != v1alpha1.OutcomeNoProcedure || got.Evidence != nil {
		t.Errorf("existing investigation changed: %+v", got)
	}
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 7 || k != 1 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want only the control incident's 7 and 1", p, k)
	}
}

func TestNoProcedure(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.create("inc-noproc", func(inc *v1alpha1.Incident) { inc.Spec.AlertName = "DiskFull" })
	inv := h.await("inc-noproc").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeNoProcedure {
		t.Errorf("outcome = %s, want NoProcedure", inv.Outcome)
	}
	if inv.Evidence != nil || inv.Decision != nil || inv.Playbook != nil || inv.Timeline != nil || inv.TimelineState != "" {
		t.Errorf("investigation = %+v, want no evidence, decision, playbook or timeline", inv)
	}
	// The target is known, so the window and catalogue a later read would use are stored.
	if want := Window(clockStart.Add(-10*time.Minute), clockStart); inv.Window == nil ||
		!inv.Window.Start.Time.Equal(want.Start) || !inv.Window.End.Time.Equal(want.End) {
		t.Errorf("window = %+v, want %v–%v", inv.Window, want.Start, want.End)
	}
	if inv.CatalogRevision != h.know.Catalog.Revision() {
		t.Errorf("catalogRevision = %q, want %q", inv.CatalogRevision, h.know.Catalog.Revision())
	}
	if inv.Target == nil || inv.Target.Namespace != "staging-demo" || inv.Target.Deployment != "demo-worker" {
		t.Errorf("target = %+v, want staging-demo/demo-worker", inv.Target)
	}
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 0 || k != 0 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want none", p, k)
	}
	if got := testutil.ToFloat64(h.metrics.notApplied.WithLabelValues(reasonTargetMismatch)); got != 0 {
		t.Errorf("mismatches = %v, want 0", got)
	}
}

func TestTargetMismatch(t *testing.T) {
	h := newHarness(t)
	h.cfg.Sources[0].Services[0].Deployment = "demo-worker-v2"
	h.start()
	h.create("inc-mismatch")
	inv := h.await("inc-mismatch").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeNoProcedure {
		t.Errorf("outcome = %s, want NoProcedure", inv.Outcome)
	}
	if inv.Evidence != nil || inv.Decision != nil || inv.Playbook != nil {
		t.Errorf("investigation = %+v, want no evidence, decision or playbook", inv)
	}
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 0 || k != 0 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want none", p, k)
	}
	if got := testutil.ToFloat64(h.metrics.notApplied.WithLabelValues(reasonTargetMismatch)); got != 1 {
		t.Errorf("mismatches = %v, want 1", got)
	}
}

// copyKnowledge copies the test knowledge into a fresh directory and returns it.
func copyKnowledge(t *testing.T) string {
	t.Helper()
	src := filepath.Join("testdata", "knowledge")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "playbooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"queries.yaml", filepath.Join("playbooks", "test.worker-capacity.yaml")} {
		b, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestAmbiguousPlaybooks: two playbooks match the alert, so neither applies.
func TestAmbiguousPlaybooks(t *testing.T) {
	dir := copyKnowledge(t)
	b, err := os.ReadFile(filepath.Join(dir, "playbooks", "test.worker-capacity.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	twin := strings.Replace(string(b), "id: test.worker-capacity", "id: test.worker-capacity-twin", 1)
	if err := os.WriteFile(filepath.Join(dir, "playbooks", "test.worker-capacity-twin.yaml"), []byte(twin), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	if h.know, err = LoadKnowledge(dir); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.create("inc-ambiguous")
	inv := h.await("inc-ambiguous").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeNoProcedure || inv.Evidence != nil || inv.Playbook != nil {
		t.Errorf("investigation = %+v, want NoProcedure without evidence or playbook", inv)
	}
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 0 || k != 0 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want none", p, k)
	}
	if got := testutil.ToFloat64(h.metrics.notApplied.WithLabelValues(reasonAmbiguous)); got != 1 {
		t.Errorf("not applied (ambiguous) = %v, want 1", got)
	}
	if got := testutil.ToFloat64(h.metrics.notApplied.WithLabelValues(reasonTargetMismatch)); got != 0 {
		t.Errorf("not applied (target mismatch) = %v, want 0", got)
	}
}

func TestNoTarget(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.create("inc-notarget", func(inc *v1alpha1.Incident) { inc.Spec.Service = "billing" })
	inv := h.await("inc-notarget").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeNoTarget {
		t.Errorf("outcome = %s, want NoTarget", inv.Outcome)
	}
	if inv.Evidence != nil || inv.Target != nil || inv.Decision != nil || inv.TimelineState != "" ||
		inv.Window != nil || inv.CatalogRevision != "" {
		t.Errorf("investigation = %+v, want no evidence, target, timeline state, window or catalogue revision", inv)
	}
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 0 || k != 0 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want none", p, k)
	}
}

// TestDeadline is Review Focus 5: Prometheus never answers. Its first query
// times out, its other queries are not sent, and the Kubernetes read still is.
func TestDeadline(t *testing.T) {
	h := newHarness(t)
	h.prom.gate = make(chan struct{}) // never closed: every call waits for its context
	h.deadline, h.queryTimeout = 300*time.Millisecond, 50*time.Millisecond
	h.start()
	h.create("inc-deadline")
	inv := h.await("inc-deadline").Status.Investigation

	if n := h.prom.callCount(); n != 1 {
		t.Errorf("prometheus calls = %d, want 1", n)
	}
	for _, r := range inv.Evidence {
		if r.Source == evidence.SourceKubernetes {
			if r.State != "available" {
				t.Errorf("%s: %+v, want available", r.ID, r)
			}
			continue
		}
		want := evidence.ClassNotAttempted // not sent after the first timed out
		if r.ID == "E1" {
			want = evidence.ClassTimeout
		}
		if r.State != "error" || r.ErrorClass != want {
			t.Errorf("%s: %+v, want error/%s", r.ID, r, want)
		}
	}
	if inv.Outcome != v1alpha1.OutcomePartial || inv.Decision == nil || inv.Decision.Kind == "action" || inv.Decision.ActionID != "" {
		t.Errorf("outcome %s, decision %+v; want Partial and no action", inv.Outcome, inv.Decision)
	}
	// The run, write included, takes about one query timeout.
	if took := h.durationSum(); took >= h.deadline.Seconds() {
		t.Errorf("investigation took %.3fs, want well within the %v deadline", took, h.deadline)
	}
}

// durationSum is the total of the observed investigation durations, in seconds.
func (h *harness) durationSum() float64 {
	h.t.Helper()
	families, err := h.reg.Gather()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, mf := range families {
		if mf.GetName() == "olorin_investigation_duration_seconds" {
			return mf.GetMetric()[0].GetHistogram().GetSampleSum()
		}
	}
	h.t.Fatal("no duration metric")
	return 0
}

func TestSourceShortCircuit(t *testing.T) {
	t.Run("unreachable: the source's other queries are not sent", func(t *testing.T) {
		h := newHarness(t)
		h.prom.class = evidence.ClassUnreachable
		h.start()
		h.create("inc-unreachable")
		inv := h.await("inc-unreachable").Status.Investigation

		if n := h.prom.callCount(); n != 1 {
			t.Errorf("prometheus calls = %d, want 1", n)
		}
		if n := h.kube.callCount(); n != 1 {
			t.Errorf("kubernetes calls = %d, want 1 (another source is unaffected)", n)
		}
		for _, r := range inv.Evidence {
			want := evidence.ClassNotAttempted
			switch {
			case r.Source == evidence.SourceKubernetes:
				want = ""
			case r.ID == "E1":
				want = evidence.ClassUnreachable
			}
			if r.ErrorClass != want {
				t.Errorf("%s: %+v, want class %q", r.ID, r, want)
			}
		}
	})
	t.Run("bad query: the source's other queries are still sent", func(t *testing.T) {
		h := newHarness(t)
		h.prom.classes = map[string]string{"queue.enqueue_rate": evidence.ClassBadQuery}
		h.start()
		h.create("inc-bad-query")
		inv := h.await("inc-bad-query").Status.Investigation

		if n := h.prom.callCount(); n != 7 {
			t.Errorf("prometheus calls = %d, want 7", n)
		}
		for _, r := range inv.Evidence {
			if r.QueryID == "queue.enqueue_rate" {
				if r.State != "error" || r.ErrorClass != evidence.ClassBadQuery {
					t.Errorf("%s: %+v, want error/bad_query", r.ID, r)
				}
			} else if r.State != "available" {
				t.Errorf("%s: %+v, want available", r.ID, r)
			}
		}
		if inv.Outcome != v1alpha1.OutcomePartial {
			t.Errorf("outcome = %s, want Partial", inv.Outcome)
		}
	})
}

// TestRunDeadline: every source answers, but slowly; queries not started
// before the run deadline are recorded as timeouts and never sent.
func TestRunDeadline(t *testing.T) {
	h := newHarness(t)
	h.prom.delay, h.kube.delay = 150*time.Millisecond, 150*time.Millisecond
	h.deadline = 300 * time.Millisecond
	h.start()
	h.create("inc-slow")
	inv := h.await("inc-slow").Status.Investigation

	// E1 answers at 150 ms and E2 at 300 ms; nothing is sent after that.
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 2 || k != 0 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want 2 and 0", p, k)
	}
	for _, r := range inv.Evidence[:2] {
		if r.State != "available" {
			t.Errorf("%s: %+v, want available", r.ID, r)
		}
	}
	for _, r := range inv.Evidence[2:] {
		if r.State != "error" || r.ErrorClass != evidence.ClassNotAttempted {
			t.Errorf("%s: %+v, want error/not_attempted", r.ID, r)
		}
	}
	if inv.Outcome != v1alpha1.OutcomePartial {
		t.Errorf("outcome = %s, want Partial", inv.Outcome)
	}
}

// TestConstructedPrometheusNeverAnswers is Review Focus 5 with the real
// Prometheus source against a server that accepts and never answers.
func TestConstructedPrometheusNeverAnswers(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	requests := 0
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); hang.Close() })

	h := newHarness(t)
	h.deadline = 300 * time.Millisecond
	h.prometheus = &prom.Source{URL: hang.URL, QueryTimeout: 50 * time.Millisecond}
	h.start()
	h.create("inc-hang")
	inv := h.await("inc-hang").Status.Investigation

	for _, r := range inv.Evidence {
		want := evidence.ClassNotAttempted
		switch {
		case r.Source == evidence.SourceKubernetes:
			if r.State != "available" {
				t.Errorf("%s: %+v, want available", r.ID, r)
			}
			continue
		case r.ID == "E1":
			want = evidence.ClassTimeout
		}
		if r.State != "error" || r.ErrorClass != want {
			t.Errorf("%s: %+v, want error/%s", r.ID, r, want)
		}
	}
	if inv.Outcome != v1alpha1.OutcomePartial || inv.Decision == nil || inv.Decision.Kind == "action" {
		t.Errorf("outcome %s, decision %+v; want Partial and no action", inv.Outcome, inv.Decision)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Errorf("requests to Prometheus = %d, want 1", requests)
	}
}

func TestTimelineStored(t *testing.T) {
	h := newHarness(t)
	at := clockStart.Add(-5 * time.Minute)
	var mu sync.Mutex
	var gotTarget evidence.Target
	var gotWindow evidence.Window
	h.timeline = func(_ context.Context, tg evidence.Target, w evidence.Window) ([]kube.Event, error) {
		mu.Lock()
		defer mu.Unlock()
		gotTarget, gotWindow = tg, w
		return []kube.Event{
			{Time: at, Type: "Normal", Object: "Deployment/demo-worker", Reason: "ScalingReplicaSet", Message: "Scaled up replica set demo-worker-6d4 to 2"},
			{Time: at.Add(time.Minute), Type: "Warning", Object: "Pod/demo-worker-6d4-x", Reason: "BackOff", Message: "Back-off restarting"},
		}, nil
	}
	h.start()
	created := h.create("inc-timeline")
	inv := h.await("inc-timeline").Status.Investigation

	want := []v1alpha1.TimelineEvent{
		{Time: metav1.NewTime(at), Type: "Normal", Object: "Deployment/demo-worker", Reason: "ScalingReplicaSet", Message: "Scaled up replica set demo-worker-6d4 to 2"},
		{Time: metav1.NewTime(at.Add(time.Minute)), Type: "Warning", Object: "Pod/demo-worker-6d4-x", Reason: "BackOff", Message: "Back-off restarting"},
	}
	if len(inv.Timeline) != len(want) || inv.TimelineState != v1alpha1.TimelineComplete {
		t.Fatalf("timeline = %+v (%q), want %+v (Complete)", inv.Timeline, inv.TimelineState, want)
	}
	for i := range want {
		g, w := inv.Timeline[i], want[i]
		if !sameSecond(g.Time.Time, w.Time.Time) || g.Type != w.Type || g.Object != w.Object || g.Reason != w.Reason || g.Message != w.Message {
			t.Errorf("timeline[%d] = %+v, want %+v", i, g, w)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if gotTarget.Namespace != "staging-demo" || gotTarget.Deployment != "demo-worker" {
		t.Errorf("timeline target = %+v", gotTarget)
	}
	if w := Window(created.Spec.StartsAt.Time, clockStart); !gotWindow.Start.Equal(w.Start) || !gotWindow.End.Equal(w.End) {
		t.Errorf("timeline window = %+v, want %+v", gotWindow, w)
	}
	if got := testutil.ToFloat64(h.metrics.eventListFailures); got != 0 {
		t.Errorf("event list failures = %v, want 0", got)
	}
}

func TestTimelineFailureIsNotFatal(t *testing.T) {
	h := newHarness(t)
	h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
		return []kube.Event{{Time: clockStart, Type: "Normal", Reason: "x"}}, errors.New("events are forbidden")
	}
	h.start()
	h.create("inc-events-fail")
	inv := h.await("inc-events-fail").Status.Investigation

	if inv.Timeline != nil || inv.TimelineState != v1alpha1.TimelineUnavailable {
		t.Errorf("timeline = %+v (%q), want none, Unavailable", inv.Timeline, inv.TimelineState)
	}
	if inv.Outcome != v1alpha1.OutcomeComplete || inv.Decision == nil || inv.Decision.Kind != "action" {
		t.Errorf("outcome %s, decision %+v; want Complete with the action", inv.Outcome, inv.Decision)
	}
	if got := testutil.ToFloat64(h.metrics.eventListFailures); got != 1 {
		t.Errorf("event list failures = %v, want 1", got)
	}
	if got := testutil.ToFloat64(h.metrics.eventListTruncations); got != 0 {
		t.Errorf("event list truncations = %v, want 0", got)
	}
}

func TestTimelineTruncatedIsStored(t *testing.T) {
	h := newHarness(t)
	h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
		return []kube.Event{{Time: clockStart, Type: "Normal", Object: "Deployment/demo-worker", Reason: "ScalingReplicaSet"}},
			fmt.Errorf("list events: %w", kube.ErrTruncated)
	}
	h.start()
	h.create("inc-events-truncated")
	inv := h.await("inc-events-truncated").Status.Investigation

	if len(inv.Timeline) != 1 || inv.Timeline[0].Reason != "ScalingReplicaSet" || inv.TimelineState != v1alpha1.TimelineTruncated {
		t.Errorf("timeline = %+v (%q), want the one event returned, Truncated", inv.Timeline, inv.TimelineState)
	}
	if inv.Outcome != v1alpha1.OutcomeComplete {
		t.Errorf("outcome = %s, want Complete", inv.Outcome)
	}
	if got := testutil.ToFloat64(h.metrics.eventListTruncations); got != 1 {
		t.Errorf("event list truncations = %v, want 1", got)
	}
	if got := testutil.ToFloat64(h.metrics.eventListFailures); got != 0 {
		t.Errorf("event list failures = %v, want 0", got)
	}
}

// TestTimelineNotReadAfterDeadline: once the run's deadline has passed the
// event list is not called; the timeline is Unavailable and no failure is
// counted.
func TestTimelineNotReadAfterDeadline(t *testing.T) {
	h := newHarness(t)
	h.prom.delay, h.kube.delay = 150*time.Millisecond, 150*time.Millisecond
	h.deadline = 300 * time.Millisecond
	var mu sync.Mutex
	listed := 0
	h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
		mu.Lock()
		defer mu.Unlock()
		listed++
		return nil, nil
	}
	h.start()
	h.create("inc-late-events")
	inv := h.await("inc-late-events").Status.Investigation

	mu.Lock()
	defer mu.Unlock()
	if listed != 0 {
		t.Errorf("event list called %d times after the deadline, want 0", listed)
	}
	if inv.TimelineState != v1alpha1.TimelineUnavailable || inv.Timeline != nil {
		t.Errorf("timeline %+v, state %q; want none, Unavailable", inv.Timeline, inv.TimelineState)
	}
	if got := testutil.ToFloat64(h.metrics.eventListFailures); got != 0 {
		t.Errorf("event list failures = %v, want 0", got)
	}
}

// TestTimelineBeforeTriage: the event timeline is read before triage's own
// reads, as it was before triage existed. Slow reads that use the run's
// deadline up cost triage records, never the timeline.
func TestTimelineBeforeTriage(t *testing.T) {
	h := newHarness(t)
	h.withTriage(nil, nil)
	h.kube.delay = 40 * time.Millisecond
	h.deadline = 400 * time.Millisecond
	var listed atomic.Int32
	h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
		listed.Add(1)
		return []kube.Event{{Time: clockStart.Add(-time.Minute), Type: "Warning", Object: "Pod/demo-worker-x", Reason: "BackOff", Message: "m"}}, nil
	}
	h.start()
	h.create("inc-timeline-first")
	inv := h.await("inc-timeline-first").Status.Investigation

	if got := listed.Load(); got != 1 {
		t.Errorf("event list called %d times, want 1", got)
	}
	if inv.TimelineState != v1alpha1.TimelineComplete || len(inv.Timeline) != 1 {
		t.Errorf("timeline %+v, state %q; want one event, Complete", inv.Timeline, inv.TimelineState)
	}
	unsent := 0
	if inv.Triage != nil {
		for _, r := range inv.Triage.Records {
			if r.ErrorClass == evidence.ClassNotAttempted {
				unsent++
			}
		}
	}
	if unsent == 0 {
		t.Error("test setup: every triage read was made, so the deadline was not used up")
	}
}

func TestTimelineIsCapped(t *testing.T) {
	h := newHarness(t)
	h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
		var out []kube.Event
		for i := range 12 {
			out = append(out, kube.Event{Time: clockStart.Add(time.Duration(i-12) * time.Minute), Type: "Normal", Reason: fmt.Sprintf("R%d", i)})
		}
		return out, nil
	}
	h.start()
	h.create("inc-events-many")
	inv := h.await("inc-events-many").Status.Investigation
	if len(inv.Timeline) != 10 || inv.Timeline[0].Reason != "R2" || inv.Timeline[9].Reason != "R11" {
		t.Errorf("timeline = %+v, want the newest 10", inv.Timeline)
	}
}

func TestWriteFailureRetries(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	patches := 0
	h.client = func(c client.WithWatch) client.Client {
		return interceptor.NewClient(c, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				mu.Lock()
				patches++
				first := patches == 1
				mu.Unlock()
				if first {
					return apierrors.NewServiceUnavailable("injected")
				}
				return c.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
		})
	}
	h.start()
	h.create("inc-retry")
	inv := h.await("inc-retry").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeComplete {
		t.Errorf("outcome = %s, want Complete", inv.Outcome)
	}
	mu.Lock()
	defer mu.Unlock()
	if patches != 2 {
		t.Errorf("status patches = %d, want 2", patches)
	}
	if got := testutil.ToFloat64(h.metrics.investigations.WithLabelValues("Complete")); got != 1 {
		t.Errorf("investigations = %v, want 1 (counted once written)", got)
	}
}

func TestRestartPicksUpPending(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.create("inc-before")
	h.await("inc-before")
	h.stopped()

	h.create("inc-pending-a")
	h.create("inc-pending-b")
	h.quiet("inc-pending-a", 300*time.Millisecond)
	calls := h.prom.callCount()

	h.start()
	for _, name := range []string{"inc-pending-a", "inc-pending-b"} {
		if inv := h.await(name).Status.Investigation; inv.Outcome != v1alpha1.OutcomeComplete {
			t.Errorf("%s: outcome = %s", name, inv.Outcome)
		}
	}
	// The incident investigated before the restart is not investigated again.
	time.Sleep(500 * time.Millisecond)
	if got := h.prom.callCount() - calls; got != 14 {
		t.Errorf("prometheus calls after restart = %d, want 14 (two incidents)", got)
	}
}

// TestStatusWritersDoNotEraseEachOther is Review Focus 3.
func TestStatusWritersDoNotEraseEachOther(t *testing.T) {
	h := newHarness(t)
	h.prom.delay = 5 * time.Millisecond
	h.start()
	const n = 20
	name := func(i int) string { return fmt.Sprintf("inc-both-%02d", i) }
	for i := range n {
		h.create(name(i))
		if i%2 == 1 {
			h.resolve(name(i))
		}
	}

	eventually(t, "every incident has phase, conditions and its investigation", func() string {
		for i := range n {
			inc := h.get(name(i))
			wantPhase := v1alpha1.PhaseFiring
			if i%2 == 1 {
				wantPhase = v1alpha1.PhaseResolved
			}
			switch {
			case inc.Status.Phase != wantPhase:
				return fmt.Sprintf("%s: phase %q, want %q", inc.Name, inc.Status.Phase, wantPhase)
			case meta.FindStatusCondition(inc.Status.Conditions, v1alpha1.ConditionResolved) == nil,
				meta.FindStatusCondition(inc.Status.Conditions, v1alpha1.ConditionSuperseded) == nil:
				return inc.Name + ": conditions missing"
			case i%2 == 0 && inc.Status.Investigation == nil:
				return inc.Name + ": no investigation"
			}
		}
		return ""
	})

	// Let queued reconciles of both controllers run, then require stillness.
	time.Sleep(500 * time.Millisecond)
	list := func() []v1alpha1.Incident {
		var l v1alpha1.IncidentList
		if err := h.c.List(context.Background(), &l, client.InNamespace(h.ns)); err != nil {
			t.Fatal(err)
		}
		return l.Items
	}
	before := map[string]string{}
	for _, inc := range list() {
		before[inc.Name] = inc.ResourceVersion
	}
	end := time.Now().Add(2 * time.Second)
	for time.Now().Before(end) {
		for _, inc := range list() {
			if inc.ResourceVersion != before[inc.Name] {
				t.Fatalf("%s: resourceVersion changed %s -> %s with nothing to do", inc.Name, before[inc.Name], inc.ResourceVersion)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Every investigation written is still there after the lifecycle
	// controller's later writes.
	investigated := 0
	for _, inc := range list() {
		if inc.Status.Investigation != nil {
			investigated++
		}
		if inc.Status.Phase == "" || len(inc.Status.Conditions) != 2 {
			t.Errorf("%s: status %+v lacks phase or conditions", inc.Name, inc.Status)
		}
	}
	if written := h.written(); float64(investigated) != written || investigated < n/2 {
		t.Errorf("%d incidents hold an investigation, %v were written", investigated, h.written())
	}
}

// TestLifecycleUpdateKeepsInvestigation checks the lifecycle controller's way
// of writing status against the investigation patch: a full status update from
// a copy read before the patch fails with a conflict, and one from a fresh copy
// keeps the investigation.
func TestLifecycleUpdateKeepsInvestigation(t *testing.T) {
	h := newHarness(t)
	h.create("inc-writers")
	stale := h.get("inc-writers")
	h.start()
	want := h.await("inc-writers").Status.Investigation
	h.stopped()

	stale.Status.Phase = v1alpha1.PhaseFiring
	if err := h.c.Status().Update(context.Background(), &stale); !apierrors.IsConflict(err) {
		t.Fatalf("status update from a stale copy: %v, want a conflict", err)
	}
	fresh := h.get("inc-writers")
	fresh.Status.Phase = v1alpha1.PhaseResolved
	if err := h.c.Status().Update(context.Background(), &fresh); err != nil {
		t.Fatal(err)
	}
	got := h.get("inc-writers")
	gotJSON, _ := json.Marshal(got.Status.Investigation)
	wantJSON, _ := json.Marshal(want)
	if got.Status.Phase != v1alpha1.PhaseResolved || string(gotJSON) != string(wantJSON) {
		t.Errorf("after a fresh update: phase %s, investigation %s; want Resolved and %s", got.Status.Phase, gotJSON, wantJSON)
	}
}

func TestResolvedDuringRun(t *testing.T) {
	h := newHarness(t)
	gate := make(chan struct{})
	h.kube.gate = gate
	h.start()
	h.create("inc-resolving")
	eventually(t, "kubernetes read started", func() string {
		if h.kube.callCount() == 0 {
			return "not yet"
		}
		return ""
	})
	h.clock.Advance(time.Second)
	h.resolve("inc-resolving")
	eventually(t, "phase Resolved", func() string {
		if p := h.get("inc-resolving").Status.Phase; p != v1alpha1.PhaseResolved {
			return "phase " + string(p)
		}
		return ""
	})
	close(gate)
	inc := h.await("inc-resolving")
	if inc.Status.Phase != v1alpha1.PhaseResolved || inc.Status.Investigation.Outcome != v1alpha1.OutcomeComplete {
		t.Errorf("phase %s, outcome %s; want Resolved and Complete", inc.Status.Phase, inc.Status.Investigation.Outcome)
	}
	time.Sleep(500 * time.Millisecond)
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 7 || k != 1 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want one run", p, k)
	}
}

// TestSpecChangeDuringRun: a spec change while the run is in progress queues
// another reconcile, which must not run the investigation again even if the
// cache does not yet show the result.
func TestSpecChangeDuringRun(t *testing.T) {
	h := newHarness(t)
	gate := make(chan struct{})
	h.kube.gate = gate
	h.start()
	h.create("inc-repeat")
	eventually(t, "kubernetes read started", func() string {
		if h.kube.callCount() == 0 {
			return "not yet"
		}
		return ""
	})
	h.clock.Advance(time.Second)
	h.updateSpec("inc-repeat", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(h.clock.Now()) })
	eventually(t, "lifecycle controller saw the spec change", func() string {
		if got := h.get("inc-repeat"); got.Status.ObservedGeneration != got.Generation {
			return "not yet"
		}
		return ""
	})
	close(gate)
	inv := h.await("inc-repeat").Status.Investigation
	time.Sleep(500 * time.Millisecond)
	if p, k := h.prom.callCount(), h.kube.callCount(); p != 7 || k != 1 {
		t.Errorf("calls: prometheus %d, kubernetes %d; want one run", p, k)
	}
	if after := h.get("inc-repeat").Status.Investigation; !after.StartedAt.Equal(&inv.StartedAt) || !sameSecond(inv.StartedAt.Time, clockStart) {
		t.Errorf("investigation rewritten: startedAt %v, first written %v, run started %v", after.StartedAt, inv.StartedAt, clockStart)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	h := newHarness(t)
	f := &flight{}
	gate := make(chan struct{})
	h.prom.gate, h.prom.flight, h.kube.flight = gate, f, f
	h.start()
	const n = 10
	for i := range n {
		h.create(fmt.Sprintf("inc-many-%02d", i))
	}
	eventually(t, "four investigations in flight", func() string {
		if now, _ := f.get(); now != maxConcurrent {
			return fmt.Sprintf("%d in flight", now)
		}
		return ""
	})
	time.Sleep(300 * time.Millisecond)
	if now, most := f.get(); now != maxConcurrent || most != maxConcurrent {
		t.Errorf("in flight %d, at most %d; want %d", now, most, maxConcurrent)
	}
	close(gate)
	for i := range n {
		h.await(fmt.Sprintf("inc-many-%02d", i))
	}
	if _, most := f.get(); most > maxConcurrent {
		t.Errorf("at most %d investigations in flight, want %d", most, maxConcurrent)
	}
}

func TestWindow(t *testing.T) {
	now := clockStart
	cases := []struct {
		name      string
		startsAt  time.Time
		wantStart time.Time
	}{
		{"recent alert: 15 minutes before it started", now.Add(-10 * time.Minute), now.Add(-25 * time.Minute)},
		{"long-firing alert: the last hour", now.Add(-5 * time.Hour), now.Add(-time.Hour)},
		{"exactly 45 minutes ago", now.Add(-45 * time.Minute), now.Add(-time.Hour)},
		{"start in the future: empty window at now", now.Add(20 * time.Minute), now},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := Window(tc.startsAt, now)
			if !w.Start.Equal(tc.wantStart) || !w.End.Equal(now) {
				t.Errorf("Window = [%v, %v], want [%v, %v]", w.Start, w.End, tc.wantStart, now)
			}
		})
	}
	t.Run("sub-second times are truncated to whole seconds", func(t *testing.T) {
		w := Window(now.Add(-10*time.Minute+300*time.Millisecond), now.Add(700*time.Millisecond))
		if !w.Start.Equal(now.Add(-25*time.Minute)) || !w.End.Equal(now) {
			t.Errorf("Window = [%v, %v], want [%v, %v]", w.Start, w.End, now.Add(-25*time.Minute), now)
		}
	})
}

func TestMetrics(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.create("inc-metrics")
	h.create("inc-metrics-notarget", func(inc *v1alpha1.Incident) { inc.Spec.Service = "billing" })
	h.await("inc-metrics")
	h.await("inc-metrics-notarget")

	for outcome, want := range map[string]float64{"Complete": 1, "NoTarget": 1, "Partial": 0} {
		if got := testutil.ToFloat64(h.metrics.investigations.WithLabelValues(outcome)); got != want {
			t.Errorf("investigations{outcome=%s} = %v, want %v", outcome, got, want)
		}
	}
	for key, want := range map[[2]string]float64{
		{"prometheus", "available"}: 7, {"kubernetes", "available"}: 1, {"prometheus", "error"}: 0,
	} {
		if got := testutil.ToFloat64(h.metrics.evidence.WithLabelValues(key[0], key[1])); got != want {
			t.Errorf("evidence%v = %v, want %v", key, got, want)
		}
	}
	families, err := h.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	observed := uint64(0)
	for _, mf := range families {
		if mf.GetName() == "olorin_investigation_duration_seconds" {
			observed = mf.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}
	if observed != 2 {
		t.Errorf("duration observations = %d, want 2 (one per run)", observed)
	}
}

func TestHypothesisIsCut(t *testing.T) {
	long := strings.Repeat("é", 600)
	d := decisionRecord(playbook.Decision{Kind: playbook.StepAction, ActionID: "a", Hypothesis: long})
	if n := utf8.RuneCountInString(d.Hypothesis); n != v1alpha1.MaxHypothesis || !utf8.ValidString(d.Hypothesis) {
		t.Errorf("hypothesis has %d characters (valid UTF-8: %v), want %d", n, utf8.ValidString(d.Hypothesis), v1alpha1.MaxHypothesis)
	}
	short := decisionRecord(playbook.Decision{Kind: playbook.StepNone, Hypothesis: "short"})
	if short.Hypothesis != "short" {
		t.Errorf("hypothesis = %q, want unchanged", short.Hypothesis)
	}
}

func TestLoadKnowledge(t *testing.T) {
	k, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	if len(k.Playbooks) != 1 || k.Playbooks[0].ID != "test.worker-capacity" || k.Catalog.Revision() == "" {
		t.Errorf("knowledge = %+v", k)
	}

	t.Run("catalogue without live fields names the file", func(t *testing.T) {
		dir := t.TempDir()
		queries := filepath.Join(dir, "queries.yaml")
		if err := os.WriteFile(queries, []byte("queries:\n  - id: q\n    unit: s\n    aggregate: last\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKnowledge(dir)
		if err == nil || !strings.Contains(err.Error(), queries) || !strings.Contains(err.Error(), `"q"`) {
			t.Errorf("error = %v, want one naming %s and the query", err, queries)
		}
	})
	t.Run("playbook with more than 32 evidence queries names the file and the limit", func(t *testing.T) {
		dir := copyKnowledge(t)
		var cat, list strings.Builder
		cat.WriteString("queries:\n")
		for i := range 33 {
			fmt.Fprintf(&cat, "  - id: q%02d\n    unit: s\n    aggregate: last\n    description: Q\n    source: prometheus\n    expr: up\n", i)
			fmt.Fprintf(&list, "  - q%02d\n", i)
		}
		if err := os.WriteFile(filepath.Join(dir, "queries.yaml"), []byte(cat.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		pbPath := filepath.Join(dir, "playbooks", "test.worker-capacity.yaml")
		pb := `id: test.wide
version: 1
match: {alert: OldestMessageAgeHigh, service: demo-worker}
evidence:
` + list.String() + `impact: {statement: s, symptom: q00, baseline: q01}
hypothesis: h
conditions:
  - {evidence: q00, op: ">=", threshold: 1}
action: {id: a, type: SetDeploymentReplicas, target: staging-demo/demo-worker, from: 2, to: 3}
`
		if err := os.WriteFile(pbPath, []byte(pb), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKnowledge(dir)
		if err == nil || !strings.Contains(err.Error(), pbPath) || !strings.Contains(err.Error(), "32") {
			t.Errorf("error = %v, want one naming %s and the limit 32", err, pbPath)
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "absent")
		if _, err := LoadKnowledge(dir); err == nil || !strings.Contains(err.Error(), dir) {
			t.Errorf("error = %v, want one naming %s", err, dir)
		}
	})
}
