package investigate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/collect/prom"
	"github.com/meal/olorin/internal/controller"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/testenv"
)

// captureEnd is the time of the last sample in the Prometheus captures. The
// stored fixtures' window ends there, so reads of the captures are fresh.
var captureEnd = time.Unix(1796318647, 0).UTC()

// scenarioFile is the part of a file in testdata/advisor/scenarios that the
// fixtures are built from: the inputs the recordings were made with.
type scenarioFile struct {
	Alert struct {
		Name, Service, Environment string
	} `json:"alert"`
	Decision string `json:"decision"`
	Evidence []struct {
		ID, QueryID, State, Unit, ErrorClass string
		Value                                float64
	} `json:"evidence"`
	Hypothesis string `json:"hypothesis"`
}

func loadScenario(t *testing.T, name string) scenarioFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "advisor", "scenarios", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var s scenarioFile
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

// scenarioInvestigation is the investigation a run would have stored for the
// named scenario: its records E1–E8 exactly as the scenario has them, its
// decision, the capture window and target namespace/demo-worker. A record the
// scenario lists after E8 is a read the advice controller makes, so it is
// not stored.
func scenarioInvestigation(t *testing.T, know *Knowledge, name, namespace string) *v1alpha1.Investigation {
	t.Helper()
	s := loadScenario(t, name)
	at := metav1.NewTime(captureEnd)
	observed := metav1.NewTime(captureEnd.Add(-30 * time.Second))
	inv := &v1alpha1.Investigation{
		Outcome: v1alpha1.OutcomeComplete, StartedAt: at, CompletedAt: at,
		Window:          &v1alpha1.TimeWindow{Start: metav1.NewTime(captureEnd.Add(-15 * time.Minute)), End: at},
		Target:          &v1alpha1.InvestigationTarget{Namespace: namespace, Deployment: "demo-worker"},
		CatalogRevision: know.Catalog.Revision(),
	}
	for _, e := range s.Evidence {
		if n, err := strconv.Atoi(strings.TrimPrefix(e.ID, "E")); err != nil || n > 8 {
			continue
		}
		q, ok := know.Catalog.Query(e.QueryID)
		if !ok {
			t.Fatalf("%s: %s is not in the test catalogue", name, e.QueryID)
		}
		rec := v1alpha1.EvidenceRecord{ID: e.ID, QueryID: e.QueryID, Source: q.Source, State: e.State, Unit: e.Unit, ErrorClass: e.ErrorClass}
		if e.State == string(evidence.StateAvailable) {
			rec.Value, rec.ObservedAt = formatNumber(e.Value), &observed
		}
		inv.Evidence = append(inv.Evidence, rec)
	}
	kind, id, _ := strings.Cut(s.Decision, " ")
	if kind == "none" {
		inv.Outcome = v1alpha1.OutcomeNoProcedure
		return inv
	}
	pb := know.Playbooks[0]
	inv.Playbook = &v1alpha1.PlaybookRef{ID: pb.ID, Version: int32(pb.Version), Revision: pb.Revision}
	inv.TimelineState = v1alpha1.TimelineComplete
	d := &v1alpha1.DecisionRecord{Kind: kind, Hypothesis: s.Hypothesis}
	if kind == "action" {
		d.ActionID = id
	} else {
		d.QueryID = id
	}
	for _, r := range inv.Evidence {
		if r.State != string(evidence.StateAvailable) {
			inv.Outcome = v1alpha1.OutcomePartial
			d.Missing = append(d.Missing, r.ID)
		}
	}
	inv.Decision = d
	return inv
}

// modelServer is an httptest server standing in for the model. It records
// the step of every request it receives, then hands the request on.
type modelServer struct {
	URL   string
	mu    sync.Mutex
	steps []string
}

func newModel(t *testing.T, h http.Handler) *modelServer {
	t.Helper()
	m := &modelServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.steps = append(m.steps, stepOf(b))
		m.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(b))
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	m.URL = srv.URL
	return m
}

// unreachableModel is a model address with nothing listening.
func unreachableModel(t *testing.T) *modelServer {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return &modelServer{URL: srv.URL}
}

func (m *modelServer) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.steps)
}

// stepOf is the schema name of a chat-completion request: the step.
func stepOf(body []byte) string {
	var req struct {
		ResponseFormat struct {
			JSONSchema struct {
				Name string `json:"name"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	_ = json.Unmarshal(body, &req)
	return req.ResponseFormat.JSONSchema.Name
}

// replay answers from the committed recordings of a real model.
func replay(t *testing.T) http.Handler {
	t.Helper()
	recs, err := advisor.LoadRecordings(filepath.Join("..", "..", "testdata", "advisor", "recordings"))
	if err != nil {
		t.Fatal(err)
	}
	return advisor.NewReplay(recs)
}

// byStep sends step-one requests to reads and step-two requests to hypotheses.
func byStep(reads, hypotheses http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		if stepOf(b) == advisor.StepHypotheses {
			hypotheses.ServeHTTP(w, r)
			return
		}
		reads.ServeHTTP(w, r)
	})
}

// blocking holds every request until release is closed or the client gives up.
func blocking(release <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.Error(w, "released", http.StatusServiceUnavailable)
	})
}

// answering answers every request with a chat completion whose message
// content is content.
func answering(content string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b, err := json.Marshal(map[string]any{
			"id": "constructed", "object": "chat.completion",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": content},
			}},
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
}

// promServer serves one Prometheus range-query body from testdata/prometheus.
func promServer(t *testing.T, file string) evidence.LiveSource {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "testdata", "prometheus", file))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return &prom.Source{URL: srv.URL}
}

// prometheusDown is a Prometheus address with nothing listening.
func prometheusDown(t *testing.T) evidence.LiveSource {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return &prom.Source{URL: srv.URL}
}

// counting counts the reads a live source is asked for.
type counting struct {
	evidence.LiveSource
	calls atomic.Int32
}

func (c *counting) Collect(ctx context.Context, q evidence.Query, t evidence.Target, w evidence.Window) evidence.Evidence {
	c.calls.Add(1)
	return c.LiveSource.Collect(ctx, q, t, w)
}

// adviceRig is a harness whose manager runs the advice controller, with the
// lifecycle and investigation controllers only when asked for.
type adviceRig struct {
	*harness
	model       *modelServer
	promReads   *counting
	kubeReads   *counting
	budget      time.Duration
	now         func() time.Time
	lifecycle   bool
	investigate bool
	// wrap wraps the advice controller's client when set.
	wrap func(client.WithWatch) client.Client
}

// newAdviceRig reads Prometheus from promSource and Kubernetes from the test
// API server; the model is m. demo-worker is configured in the test
// namespace, where the stored investigations name it.
func newAdviceRig(t *testing.T, m *modelServer, promSource evidence.LiveSource) *adviceRig {
	t.Helper()
	h := newHarness(t)
	h.cfg = configIn(h.ns)
	return &adviceRig{
		harness: h, model: m, budget: 20 * time.Second, now: time.Now,
		promReads: &counting{LiveSource: promSource},
		kubeReads: &counting{LiveSource: &kube.Source{Reader: h.c}},
	}
}

func (r *adviceRig) start() {
	h := r.harness
	h.t.Helper()
	if h.stopped != nil {
		h.t.Fatal("manager already running")
	}
	mgr, err := ctrl.NewManager(h.rest, ctrl.Options{
		Scheme:                 h.c.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{h.ns: {}}},
		Controller:             ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if r.lifecycle {
		lifecycle := &controller.IncidentReconciler{Client: mgr.GetClient(), Retention: time.Hour, Now: h.clock.Now}
		if err := lifecycle.SetupWithManager(mgr); err != nil {
			h.t.Fatal(err)
		}
	}
	h.reg = prometheus.NewRegistry()
	h.metrics = NewMetrics(h.reg)
	h.awaited = map[string]bool{}
	if r.investigate {
		inv := &Reconciler{
			Client: mgr.GetClient(), Config: h.cfg, Knowledge: h.know, Now: h.clock.Now, Metrics: h.metrics,
			Sources: map[string]evidence.LiveSource{evidence.SourcePrometheus: h.prom, evidence.SourceKubernetes: h.kube},
		}
		if err := inv.SetupWithManager(mgr); err != nil {
			h.t.Fatal(err)
		}
	}
	adv := &AdviceReconciler{
		Client: mgr.GetClient(), Config: h.cfg, Knowledge: h.know,
		Sources: map[string]evidence.LiveSource{evidence.SourcePrometheus: r.promReads, evidence.SourceKubernetes: r.kubeReads},
		Advisor: &advisor.Client{URL: r.model.URL, Model: "recorded"},
		Budget:  r.budget, Now: r.now, Metrics: h.metrics,
	}
	if r.wrap != nil {
		adv.Client = r.wrap(h.watchClient())
	}
	if err := adv.SetupWithManager(mgr); err != nil {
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

// stored creates a firing incident of the named scenario's alert and stores
// the scenario's investigation in its status. It returns the stored
// investigation.
func (r *adviceRig) stored(name, scenario string, mutate ...func(*v1alpha1.Incident)) *v1alpha1.Investigation {
	r.t.Helper()
	s := loadScenario(r.t, scenario)
	r.create(name, append([]func(*v1alpha1.Incident){func(inc *v1alpha1.Incident) {
		inc.Spec.AlertName, inc.Spec.Service, inc.Spec.Environment = s.Alert.Name, s.Alert.Service, s.Alert.Environment
	}}, mutate...)...)
	inv := scenarioInvestigation(r.t, r.know, scenario, r.ns)
	r.setStatus(name, func(st *v1alpha1.IncidentStatus) { st.Investigation = inv })
	return r.get(name).Status.Investigation
}

// awaitAdvice waits for the incident's advice and for the metrics of every
// assessment awaited so far, which move just after the write.
func (r *adviceRig) awaitAdvice(name string) v1alpha1.Incident {
	r.t.Helper()
	var got v1alpha1.Incident
	eventually(r.t, "advice of "+name, func() string {
		got = r.get(name)
		if got.Status.Investigation == nil || got.Status.Investigation.Advice == nil {
			return "no advice"
		}
		return ""
	})
	r.awaited[name] = true
	eventually(r.t, "metrics of "+name, func() string {
		if n := r.assessed(); n < float64(len(r.awaited)) {
			return fmt.Sprintf("%v assessments counted, want %d", n, len(r.awaited))
		}
		return ""
	})
	return got
}

// assessed is the number of assessments the metrics count.
func (r *adviceRig) assessed() float64 {
	total := 0.0
	for _, s := range []v1alpha1.AdviceState{v1alpha1.AdviceComplete, v1alpha1.AdviceRejected, v1alpha1.AdviceNoEvidence, v1alpha1.AdviceFailed} {
		total += testutil.ToFloat64(r.metrics.assessments.WithLabelValues(string(s)))
	}
	return total
}

// still fails the test if, within d, the model gets a request beyond the
// want it had, or the named incidents get advice.
func (r *adviceRig) still(d time.Duration, want int, unadvised ...string) {
	r.t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if got := r.model.requests(); len(got) != want {
			r.t.Fatalf("model requests = %v, want %d", got, want)
		}
		for _, name := range unadvised {
			if inv := r.get(name).Status.Investigation; inv != nil && inv.Advice != nil {
				r.t.Fatalf("%s: unexpected advice %+v", name, inv.Advice)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// withoutAdvice is the JSON of inv with its advice left out.
func withoutAdvice(t *testing.T, inv *v1alpha1.Investigation) string {
	t.Helper()
	c := inv.DeepCopy()
	c.Advice = nil
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// checkCitations checks that every ID a hypothesis cites is an available
// record of inv and that every cited read is of the query reads names for it.
func checkCitations(t *testing.T, inv *v1alpha1.Investigation, reads map[string]string) {
	t.Helper()
	all := map[string]v1alpha1.EvidenceRecord{}
	for _, r := range append(slices.Clone(inv.Evidence), inv.Advice.Reads...) {
		all[r.ID] = r
	}
	isRead := map[string]bool{}
	for _, r := range inv.Advice.Reads {
		isRead[r.ID] = true
	}
	for _, h := range inv.Advice.Hypotheses {
		for _, id := range h.Evidence {
			rec, ok := all[id]
			switch {
			case !ok:
				t.Errorf("hypothesis %q cites %s, which is no record", h.Text, id)
			case rec.State != string(evidence.StateAvailable):
				t.Errorf("hypothesis %q cites %s, which is %s", h.Text, id, rec.State)
			case isRead[id] && rec.QueryID != reads[id]:
				t.Errorf("hypothesis %q cites read %s of %s, want %s", h.Text, id, rec.QueryID, reads[id])
			}
		}
	}
}

func cites(adv *v1alpha1.Advice, id string) bool {
	for _, h := range adv.Hypotheses {
		if slices.Contains(h.Evidence, id) {
			return true
		}
	}
	return false
}

func TestAdviceScenarioB(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), promServer(t, "range-table.json"))
	before := rig.stored("inc-b", "b-pool")
	rig.start()
	inv := rig.awaitAdvice("inc-b").Status.Investigation
	adv := inv.Advice

	if adv.State != v1alpha1.AdviceComplete || adv.ErrorClass != "" {
		t.Fatalf("advice = %+v, want Complete", adv)
	}
	if adv.Model != "recorded" || adv.PromptRevision != advisor.PromptRevision() || adv.CompletedAt.Before(&adv.StartedAt) {
		t.Errorf("model %q, prompt revision %q, started %v, completed %v", adv.Model, adv.PromptRevision, adv.StartedAt, adv.CompletedAt)
	}
	if len(adv.Reads) != 1 {
		t.Fatalf("reads = %+v, want the playbook's read only (the model chose none)", adv.Reads)
	}
	e9 := adv.Reads[0]
	if e9.ID != "E9" || e9.RequestedBy != v1alpha1.RequestedByPlaybook || e9.QueryID != "database.pool_connections_by_client" ||
		e9.State != string(evidence.StateAvailable) || e9.Source != evidence.SourcePrometheus || e9.ObservedAt == nil {
		t.Errorf("playbook read = %+v", e9)
	}
	wantRows := []v1alpha1.EvidenceRow{{Label: "api", Value: "9"}, {Label: "worker-2", Value: "9"}, {Label: "report", Value: "4"}}
	if !slices.Equal(e9.Rows, wantRows) || e9.Value != "" {
		t.Errorf("rows = %+v, value %q; want %+v from range-table.json (synthetic)", e9.Rows, e9.Value, wantRows)
	}
	if len(adv.Hypotheses) != 2 || adv.Dropped != 0 || !cites(adv, "E9") {
		t.Errorf("hypotheses = %+v, dropped %d; want the two recorded, one citing E9", adv.Hypotheses, adv.Dropped)
	}
	checkCitations(t, inv, map[string]string{"E9": "database.pool_connections_by_client"})
	if got, want := withoutAdvice(t, inv), withoutAdvice(t, before); got != want {
		t.Errorf("investigation changed:\n got %s\nwant %s", got, want)
	}
	if got := rig.model.requests(); !slices.Equal(got, []string{advisor.StepReads, advisor.StepHypotheses}) {
		t.Errorf("model requests = %v", got)
	}
	if got := testutil.ToFloat64(rig.metrics.assessments.WithLabelValues("Complete")); got != 1 {
		t.Errorf("Complete assessments = %v, want 1", got)
	}
	if n := testutil.CollectAndCount(rig.metrics.modelCallDuration, "olorin_advice_model_call_duration_seconds"); n != 2 {
		t.Errorf("model call duration series = %d, want 2 (one per step)", n)
	}
	for _, step := range []string{advisor.StepReads, advisor.StepHypotheses} {
		if got := testutil.ToFloat64(rig.metrics.tokens.WithLabelValues(step, "completion")); got <= 0 {
			t.Errorf("completion tokens of %s = %v, want the recorded usage", step, got)
		}
	}
}

func TestAdviceScenarioA(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), prometheusDown(t))
	before := rig.stored("inc-a", "a-scale")
	rig.start()
	inv := rig.awaitAdvice("inc-a").Status.Investigation
	adv := inv.Advice

	if adv.State != v1alpha1.AdviceComplete || len(adv.Reads) != 0 || len(adv.Hypotheses) != 2 || adv.Dropped != 0 {
		t.Fatalf("advice = %+v, want Complete with no reads and the two recorded hypotheses", adv)
	}
	checkCitations(t, inv, nil)
	if got, want := withoutAdvice(t, inv), withoutAdvice(t, before); got != want {
		t.Errorf("investigation changed:\n got %s\nwant %s", got, want)
	}
	if p, k := rig.promReads.calls.Load(), rig.kubeReads.calls.Load(); p != 0 || k != 0 {
		t.Errorf("reads: prometheus %d, kubernetes %d; want none (an action decision has no playbook read)", p, k)
	}
}

// readyDeployment creates demo-worker in the namespace with two ready replicas.
func readyDeployment(t *testing.T, c client.Client, ns string) {
	t.Helper()
	ctx := context.Background()
	labels := map[string]string{"app": "demo-worker"}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "demo-worker"},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "w", Image: "example.invalid/w:1"}}},
			},
		},
	}
	if err := c.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	d.Status = appsv1.DeploymentStatus{Replicas: 2, ReadyReplicas: 2}
	if err := c.Status().Update(ctx, d); err != nil {
		t.Fatal(err)
	}
}

func TestAdviceNoProcedure(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), promServer(t, "range-healthy.json"))
	readyDeployment(t, rig.c, rig.ns)
	before := rig.stored("inc-noproc", "no-procedure")
	rig.start()
	inv := rig.awaitAdvice("inc-noproc").Status.Investigation
	adv := inv.Advice

	if adv.State != v1alpha1.AdviceComplete || len(adv.Hypotheses) == 0 {
		t.Fatalf("advice = %+v, want Complete", adv)
	}
	want := map[string]string{
		"E1": "worker.ready_replicas", "E2": "queue.enqueue_rate", "E3": "queue.dequeue_rate", "E4": "database.connection_wait_p95",
	}
	if len(adv.Reads) != 4 {
		t.Fatalf("reads = %+v, want the model's four", adv.Reads)
	}
	for _, r := range adv.Reads {
		if r.QueryID != want[r.ID] || r.RequestedBy != v1alpha1.RequestedByModel || r.State != string(evidence.StateAvailable) {
			t.Errorf("read %+v, want %s of %s, requested by the model, available", r, r.ID, want[r.ID])
		}
	}
	if r := adv.Reads[0]; r.Source != evidence.SourceKubernetes || r.Value != "2" {
		t.Errorf("ready replicas = %+v, want 2 from kubernetes", r)
	}
	checkCitations(t, inv, want)
	if got, want := withoutAdvice(t, inv), withoutAdvice(t, before); got != want {
		t.Errorf("investigation changed:\n got %s\nwant %s", got, want)
	}
	if p, k := rig.promReads.calls.Load(), rig.kubeReads.calls.Load(); p != 3 || k != 1 {
		t.Errorf("reads: prometheus %d, kubernetes %d; want 3 and 1", p, k)
	}
}

func TestAdvicePrometheusDown(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), prometheusDown(t))
	rig.stored("inc-down", "c-prometheus-down")
	rig.start()
	inv := rig.awaitAdvice("inc-down").Status.Investigation
	adv := inv.Advice

	if adv.State != v1alpha1.AdviceComplete || len(adv.Hypotheses) == 0 {
		t.Fatalf("advice = %+v, want Complete", adv)
	}
	want := []v1alpha1.EvidenceRecord{
		{ID: "E9", QueryID: "worker.busy_workers", Source: evidence.SourcePrometheus, State: "error", Unit: "workers",
			ErrorClass: evidence.ClassUnreachable, RequestedBy: v1alpha1.RequestedByModel},
		{ID: "E10", QueryID: "database.pool_connections_in_use", Source: evidence.SourcePrometheus, State: "error", Unit: "connections",
			ErrorClass: evidence.ClassNotAttempted, RequestedBy: v1alpha1.RequestedByModel},
	}
	if !reflect.DeepEqual(adv.Reads, want) {
		t.Errorf("reads = %+v, want %+v", adv.Reads, want)
	}
	checkCitations(t, inv, nil)
	// The decision's query is E1's: there is no playbook read, and after the
	// first failed read Prometheus is not asked again.
	if p := rig.promReads.calls.Load(); p != 1 {
		t.Errorf("prometheus reads = %d, want 1", p)
	}
}

func TestAdviceRunsOnce(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), prometheusDown(t))
	rig.stored("inc-once", "a-scale")
	rig.start()
	first := rig.awaitAdvice("inc-once").Status.Investigation.Advice
	if got := len(rig.model.requests()); got != 2 {
		t.Fatalf("model requests = %d, want 2", got)
	}
	// Spec labels are immutable; a later delivery changes lastReceivedAt, and
	// metadata labels can change at any time. Both reach the controller.
	rig.clock.Advance(time.Second)
	rig.updateSpec("inc-once", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(rig.clock.Now()) })
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		inc := rig.get("inc-once")
		inc.Labels["touched"] = "yes"
		return rig.c.Update(context.Background(), &inc)
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.still(time.Second, 2)
	if after := rig.get("inc-once").Status.Investigation.Advice; !after.StartedAt.Equal(&first.StartedAt) {
		t.Errorf("advice rewritten: startedAt %v, first %v", after.StartedAt, first.StartedAt)
	}
}

func TestAdviceSkips(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), prometheusDown(t))
	rig.create("inc-notarget")
	rig.setStatus("inc-notarget", func(s *v1alpha1.IncidentStatus) {
		at := metav1.NewTime(captureEnd)
		s.Investigation = &v1alpha1.Investigation{Outcome: v1alpha1.OutcomeNoTarget, StartedAt: at, CompletedAt: at}
	})
	rig.stored("inc-resolved", "a-scale", func(inc *v1alpha1.Incident) {
		end := metav1.NewTime(rig.clock.Now())
		inc.Spec.State, inc.Spec.EndsAt = v1alpha1.StateResolved, &end
	})
	rig.stored("inc-superseded", "a-scale")
	rig.setStatus("inc-superseded", func(s *v1alpha1.IncidentStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionTrue, Reason: "LaterEpisode", Message: "test",
		})
	})
	rig.stored("inc-advised", "a-scale")
	existing := &v1alpha1.Advice{
		State: v1alpha1.AdviceFailed, ErrorClass: evidence.ClassTimeout, Model: "earlier", PromptRevision: "sha256:000000000000",
		StartedAt: metav1.NewTime(captureEnd), CompletedAt: metav1.NewTime(captureEnd),
	}
	rig.setStatus("inc-advised", func(s *v1alpha1.IncidentStatus) { s.Investigation.Advice = existing })
	// A control incident shows the controller is running.
	rig.stored("inc-control", "a-scale")

	rig.start()
	rig.awaitAdvice("inc-control")
	rig.still(500*time.Millisecond, 2, "inc-notarget", "inc-resolved", "inc-superseded")
	if got := rig.get("inc-advised").Status.Investigation.Advice; got.Model != "earlier" || got.State != v1alpha1.AdviceFailed {
		t.Errorf("existing advice changed: %+v", got)
	}
}

func TestAdviceSkipsOldRecords(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), promServer(t, "range-healthy.json"))
	readyDeployment(t, rig.c, rig.ns)
	rig.stored("inc-nowindow", "no-procedure")
	rig.setStatus("inc-nowindow", func(s *v1alpha1.IncidentStatus) { s.Investigation.Window = nil })
	rig.stored("inc-othercatalog", "no-procedure")
	rig.setStatus("inc-othercatalog", func(s *v1alpha1.IncidentStatus) { s.Investigation.CatalogRevision = "sha256:000000000000" })
	rig.stored("inc-control", "a-scale")

	rig.start()
	rig.awaitAdvice("inc-control")
	rig.still(500*time.Millisecond, 2, "inc-nowindow", "inc-othercatalog")
	if p, k := rig.promReads.calls.Load(), rig.kubeReads.calls.Load(); p != 0 || k != 0 {
		t.Errorf("reads: prometheus %d, kubernetes %d; want none", p, k)
	}
}

func TestAdviceModelUnreachable(t *testing.T) {
	rig := newAdviceRig(t, unreachableModel(t), promServer(t, "range-table.json"))
	rig.stored("inc-unreachable", "b-pool")
	rig.start()
	adv := rig.awaitAdvice("inc-unreachable").Status.Investigation.Advice

	if adv.State != v1alpha1.AdviceFailed || adv.ErrorClass != evidence.ClassUnreachable || len(adv.Hypotheses) != 0 {
		t.Errorf("advice = %+v, want Failed/unreachable", adv)
	}
	if len(adv.Reads) != 1 || adv.Reads[0].ID != "E9" || adv.Reads[0].RequestedBy != v1alpha1.RequestedByPlaybook ||
		adv.Reads[0].State != string(evidence.StateAvailable) {
		t.Errorf("reads = %+v, want the playbook's read, available", adv.Reads)
	}
	rig.still(500*time.Millisecond, 0)
	if p := rig.promReads.calls.Load(); p != 1 {
		t.Errorf("prometheus reads = %d, want the playbook's read once", p)
	}
}

func TestAdviceBudget(t *testing.T) {
	t.Run("the model never answers step one", func(t *testing.T) {
		release := make(chan struct{})
		rig := newAdviceRig(t, newModel(t, blocking(release)), prometheusDown(t))
		t.Cleanup(func() { close(release) })
		rig.budget = time.Second
		before := rig.stored("inc-budget-reads", "a-scale")
		began := time.Now()
		rig.start()
		inv := rig.awaitAdvice("inc-budget-reads").Status.Investigation
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("advice written after %v, want within 5s", took)
		}
		if adv := inv.Advice; adv.State != v1alpha1.AdviceFailed || adv.ErrorClass != evidence.ClassTimeout {
			t.Errorf("advice = %+v, want Failed/timeout", adv)
		}
		if got := rig.model.requests(); !slices.Equal(got, []string{advisor.StepReads}) {
			t.Errorf("model requests = %v, want step one only", got)
		}
		if got, want := withoutAdvice(t, inv), withoutAdvice(t, before); got != want {
			t.Errorf("investigation changed:\n got %s\nwant %s", got, want)
		}
	})
	t.Run("the model never answers step two", func(t *testing.T) {
		release := make(chan struct{})
		rig := newAdviceRig(t, newModel(t, byStep(replay(t), blocking(release))), promServer(t, "range-table.json"))
		t.Cleanup(func() { close(release) })
		rig.budget = time.Second
		rig.stored("inc-budget-hypotheses", "b-pool")
		began := time.Now()
		rig.start()
		adv := rig.awaitAdvice("inc-budget-hypotheses").Status.Investigation.Advice
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("advice written after %v, want within 5s", took)
		}
		if adv.State != v1alpha1.AdviceFailed || adv.ErrorClass != evidence.ClassTimeout {
			t.Errorf("advice = %+v, want Failed/timeout", adv)
		}
		if len(adv.Reads) != 1 || adv.Reads[0].ID != "E9" || adv.Reads[0].State != string(evidence.StateAvailable) {
			t.Errorf("reads = %+v, want the playbook's read kept", adv.Reads)
		}
		if got := rig.model.requests(); !slices.Equal(got, []string{advisor.StepReads, advisor.StepHypotheses}) {
			t.Errorf("model requests = %v, want both steps", got)
		}
	})
}

func TestAdviceRejected(t *testing.T) {
	// Constructed: a server bound by the schema can still put numbers in the
	// text; every hypothesis here does.
	numbers := `{"hypotheses":[` +
		`{"text":"The queue grew by 220 seconds.","evidence":["E1"]},` +
		`{"text":"Only 2 replicas are ready.","evidence":["E5"]},` +
		`{"text":"Dequeue runs at 10 per second.","evidence":["E4"]}]}`
	rig := newAdviceRig(t, newModel(t, byStep(replay(t), answering(numbers))), prometheusDown(t))
	rig.stored("inc-rejected", "a-scale")
	rig.start()
	adv := rig.awaitAdvice("inc-rejected").Status.Investigation.Advice

	if adv.State != v1alpha1.AdviceRejected || adv.Dropped != 3 || len(adv.Hypotheses) != 0 || adv.ErrorClass != "" {
		t.Errorf("advice = %+v, want Rejected with 3 dropped", adv)
	}
	if got := testutil.ToFloat64(rig.metrics.hypothesesDropped); got != 3 {
		t.Errorf("dropped hypotheses counted = %v, want 3", got)
	}
}

func TestAdviceNoEvidence(t *testing.T) {
	// No Deployment and no Prometheus: every read the model asks for fails.
	rig := newAdviceRig(t, newModel(t, replay(t)), prometheusDown(t))
	rig.stored("inc-noevidence", "no-procedure")
	rig.start()
	adv := rig.awaitAdvice("inc-noevidence").Status.Investigation.Advice

	if adv.State != v1alpha1.AdviceNoEvidence || len(adv.Hypotheses) != 0 {
		t.Errorf("advice = %+v, want NoEvidence", adv)
	}
	if len(adv.Reads) != 4 {
		t.Errorf("reads = %+v, want the model's four", adv.Reads)
	}
	for _, r := range adv.Reads {
		if r.State == string(evidence.StateAvailable) {
			t.Errorf("read %+v is available", r)
		}
	}
	if got := rig.model.requests(); !slices.Equal(got, []string{advisor.StepReads}) {
		t.Errorf("model requests = %v, want step one only", got)
	}
}

// stage2CRD is the chart's Incident CRD with status.investigation.advice
// removed from its schema: what a cluster has when the CRD was not applied on
// upgrade from the previous version.
func stage2CRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := chartCRD(t)
	for i := range crd.Spec.Versions {
		status := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"]
		inv := status.Properties["investigation"]
		if _, ok := inv.Properties["advice"]; !ok {
			t.Fatal("test setup: the generated CRD has no status.investigation.advice")
		}
		delete(inv.Properties, "advice")
		status.Properties["investigation"] = inv
		crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"] = status
	}
	return crd
}

// TestAdviceOldCRD is Review Focus 4: with a CRD that prunes the advice the
// patch succeeds and stores nothing. Every reconcile reports the old CRD; the
// model is asked once.
func TestAdviceOldCRD(t *testing.T) {
	_, c := envWithCRD(t, stage2CRD(t))
	know, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	ns := testenv.Namespace(t, c)
	m := newModel(t, replay(t))
	inc := &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "inc-oldcrd"},
		Spec: v1alpha1.IncidentSpec{
			Source: sourceName, Cluster: "demo", Environment: "staging", AlertName: alertName, Service: "demo-worker",
			Fingerprint: "inc-oldcrd", StartsAt: metav1.NewTime(captureEnd.Add(-10 * time.Minute)), State: v1alpha1.StateFiring,
			FirstReceivedAt: metav1.NewTime(captureEnd), LastReceivedAt: metav1.NewTime(captureEnd),
		},
	}
	if err := c.Create(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	inc.Status.Investigation = scenarioInvestigation(t, know, "a-scale", ns)
	if err := c.Status().Update(context.Background(), inc); err != nil {
		t.Fatal(err)
	}

	r := &AdviceReconciler{
		Client: c, reader: c, Config: configIn(ns), Knowledge: know,
		Sources: map[string]evidence.LiveSource{evidence.SourcePrometheus: prometheusDown(t), evidence.SourceKubernetes: &kube.Source{Reader: c}},
		Advisor: &advisor.Client{URL: m.URL, Model: "recorded"},
		Now:     time.Now, Metrics: NewMetrics(prometheus.NewRegistry()),
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inc)}
	for i := range 3 {
		_, err := r.Reconcile(context.Background(), req)
		if !errors.Is(err, ErrOldCRD) {
			t.Fatalf("reconcile %d: %v, want ErrOldCRD", i+1, err)
		}
	}
	if got := m.requests(); !slices.Equal(got, []string{advisor.StepReads, advisor.StepHypotheses}) {
		t.Errorf("model requests = %v, want one pair", got)
	}
	var stored v1alpha1.Incident
	if err := c.Get(context.Background(), req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Investigation == nil || stored.Status.Investigation.Advice != nil {
		t.Fatalf("test setup: the API server stored %+v", stored.Status.Investigation)
	}
	if got := testutil.ToFloat64(r.Metrics.assessments.WithLabelValues("Complete")); got != 0 {
		t.Errorf("assessments counted = %v, want 0", got)
	}
}

// tickingClock returns a later second on every call.
type tickingClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *tickingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

func TestAdviceWriteRetried(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), prometheusDown(t))
	// The stored window ends at captureEnd; the clock runs on from there.
	rig.now = (&tickingClock{t: captureEnd}).Now
	var mu sync.Mutex
	var patches [][]byte
	rig.wrap = func(c client.WithWatch) client.Client {
		return interceptor.NewClient(c, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				data, err := p.Data(obj)
				if err != nil {
					return err
				}
				mu.Lock()
				patches = append(patches, data)
				first := len(patches) == 1
				mu.Unlock()
				if first {
					// Constructed: the API server refuses the first write.
					return apierrors.NewServiceUnavailable("injected")
				}
				return c.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
		})
	}
	rig.stored("inc-retry", "a-scale")
	rig.start()
	adv := rig.awaitAdvice("inc-retry").Status.Investigation.Advice

	mu.Lock()
	defer mu.Unlock()
	if len(patches) != 2 {
		t.Fatalf("status patches = %d, want 2", len(patches))
	}
	var first struct {
		Status struct {
			Investigation struct {
				Advice v1alpha1.Advice `json:"advice"`
			} `json:"investigation"`
		} `json:"status"`
	}
	if err := json.Unmarshal(patches[0], &first); err != nil {
		t.Fatal(err)
	}
	if tried := first.Status.Investigation.Advice; !tried.StartedAt.Equal(&adv.StartedAt) || tried.State != adv.State {
		t.Errorf("written advice started %v (%s), first attempt %v (%s); want the same", adv.StartedAt, adv.State, tried.StartedAt, tried.State)
	}
	if string(patches[0]) != string(patches[1]) {
		t.Errorf("patches differ:\n%s\n%s", patches[0], patches[1])
	}
	if got := rig.model.requests(); !slices.Equal(got, []string{advisor.StepReads, advisor.StepHypotheses}) {
		t.Errorf("model requests = %v, want one pair", got)
	}
}

// TestAdviceResolvedMeanwhile is Review Focus 5.
func TestAdviceResolvedMeanwhile(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	recorded := replay(t)
	held := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		recorded.ServeHTTP(w, r)
	})
	rig := newAdviceRig(t, newModel(t, byStep(held, recorded)), prometheusDown(t))
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	rig.lifecycle = true
	var writes atomic.Int32
	rig.wrap = func(c client.WithWatch) client.Client {
		return interceptor.NewClient(c, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				writes.Add(1)
				return c.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
		})
	}
	rig.stored("inc-resolving", "a-scale")
	rig.start()
	select {
	case <-entered:
	case <-time.After(deadline):
		t.Fatal("the model was not asked")
	}
	rig.clock.Advance(time.Second)
	rig.resolve("inc-resolving")
	eventually(t, "phase Resolved", func() string {
		if p := rig.get("inc-resolving").Status.Phase; p != v1alpha1.PhaseResolved {
			return "phase " + string(p)
		}
		return ""
	})
	close(release)
	inc := rig.awaitAdvice("inc-resolving")

	if inc.Status.Investigation.Advice.State != v1alpha1.AdviceComplete {
		t.Errorf("advice = %+v, want Complete", inc.Status.Investigation.Advice)
	}
	rig.still(time.Second, 2)
	inc = rig.get("inc-resolving")
	if inc.Status.Phase != v1alpha1.PhaseResolved || !meta.IsStatusConditionTrue(inc.Status.Conditions, v1alpha1.ConditionResolved) ||
		meta.FindStatusCondition(inc.Status.Conditions, v1alpha1.ConditionSuperseded) == nil {
		t.Errorf("status = phase %s, conditions %+v; want Resolved with both conditions", inc.Status.Phase, inc.Status.Conditions)
	}
	if got := writes.Load(); got != 1 {
		t.Errorf("advice writes = %d, want 1", got)
	}
}

func TestAdviceConcurrentWriters(t *testing.T) {
	rig := newAdviceRig(t, newModel(t, replay(t)), prometheusDown(t))
	// Under these values the test playbook decides to read the pool by
	// client, the decision of the recorded b-pool scenario; the stub answers
	// that read with a single value.
	values := maps.Clone(healthy)
	values["database.connection_wait_p95"] = 850
	values["database.pool_connections_by_client"] = 19
	rig.prom = &stub{name: evidence.SourcePrometheus, values: values, delay: 5 * time.Millisecond}
	rig.kube = &stub{name: evidence.SourceKubernetes, values: values}
	// The advice controller's playbook read goes to the same stub.
	rig.promReads = &counting{LiveSource: rig.prom}
	// The investigation controller stores the configured target; the test
	// playbook acts on staging-demo/demo-worker.
	rig.cfg = newHarnessConfig()
	rig.lifecycle, rig.investigate = true, true
	rig.start()

	const n = 10
	name := func(i int) string { return fmt.Sprintf("inc-writers-%02d", i) }
	for i := range n {
		rig.create(name(i))
		if i%2 == 1 {
			rig.resolve(name(i))
		}
	}
	eventually(t, "every incident has its phase and conditions, every firing one its investigation and advice", func() string {
		for i := range n {
			inc := rig.get(name(i))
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
			case i%2 == 0 && inc.Status.Investigation.Advice == nil:
				return inc.Name + ": no advice"
			}
		}
		return ""
	})
	for i := 0; i < n; i += 2 {
		inv := rig.get(name(i)).Status.Investigation
		if inv.Outcome != v1alpha1.OutcomeComplete || inv.Decision == nil || inv.Decision.QueryID != "database.pool_connections_by_client" {
			t.Errorf("%s: investigation %+v, want Complete with the b-pool decision", name(i), inv)
		}
		if adv := inv.Advice; adv.State != v1alpha1.AdviceComplete || len(adv.Reads) != 1 || adv.Reads[0].ID != "E9" {
			t.Errorf("%s: advice %+v, want Complete with the playbook's read E9", name(i), adv)
		}
	}
}
