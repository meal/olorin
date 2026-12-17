package investigate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/testenv"
)

// TestNextStep: what the controller does with an Incident follows from its
// state, its stored investigation and the reinvestigate annotation alone.
func TestNextStep(t *testing.T) {
	inv := func(run int32, request string) *v1alpha1.Investigation {
		return &v1alpha1.Investigation{Outcome: v1alpha1.OutcomeComplete, Run: run, Request: request}
	}
	long := strings.Repeat("a", v1alpha1.MaxRequestLength)
	cases := []struct {
		name       string
		annotation string
		inv        *v1alpha1.Investigation
		state      v1alpha1.IncidentState
		superseded bool
		want       runStep
	}{
		{name: "first", want: runStep{run: true}},
		{name: "first, annotated", annotation: "r1", want: runStep{run: true, request: "r1"}},
		{name: "first, invalid annotation", annotation: "r 1", want: runStep{run: true, refused: rerunInvalid}},
		{name: "investigated", inv: inv(0, "")},
		{name: "answered", annotation: "r1", inv: inv(0, "r1")},
		{name: "asked", annotation: "r1", inv: inv(0, ""), want: runStep{run: true, rerun: true, request: "r1"}},
		{name: "asked again", annotation: "r2", inv: inv(2, "r1"), want: runStep{run: true, rerun: true, request: "r2"}},
		{name: "longest token", annotation: long, inv: inv(0, ""), want: runStep{run: true, rerun: true, request: long}},
		{name: "fourth re-run", annotation: "r5", inv: inv(4, "r4"), want: runStep{run: true, rerun: true, request: "r5"}},
		{name: "limit", annotation: "r6", inv: inv(5, "r5"), want: runStep{refused: rerunLimit}},
		{name: "limit, answered", annotation: "r5", inv: inv(5, "r5")},
		{name: "too long", annotation: long + "a", inv: inv(0, ""), want: runStep{refused: rerunInvalid}},
		{name: "space", annotation: "r 1", inv: inv(0, ""), want: runStep{refused: rerunInvalid}},
		{name: "newline", annotation: "r1\n", inv: inv(0, ""), want: runStep{refused: rerunInvalid}},
		{name: "not ASCII", annotation: "żądanie", inv: inv(0, ""), want: runStep{refused: rerunInvalid}},
		{name: "control", annotation: "r\x1b[2J", inv: inv(0, ""), want: runStep{refused: rerunInvalid}},
		{name: "invalid past the limit", annotation: "r 6", inv: inv(5, "r5"), want: runStep{refused: rerunInvalid}},
		{name: "annotation removed", inv: inv(2, "r1")},
		{name: "resolved", annotation: "r1", inv: inv(0, ""), state: v1alpha1.StateResolved},
		{name: "resolved, never investigated", annotation: "r1", state: v1alpha1.StateResolved},
		{name: "superseded", annotation: "r1", inv: inv(0, ""), superseded: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc := &v1alpha1.Incident{Spec: v1alpha1.IncidentSpec{State: v1alpha1.StateFiring}}
			if tc.state != "" {
				inc.Spec.State = tc.state
			}
			if tc.annotation != "" {
				inc.Annotations = map[string]string{v1alpha1.AnnotationReinvestigate: tc.annotation}
			}
			if tc.superseded {
				inc.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionTrue}}
			}
			inc.Status.Investigation = tc.inv
			if got := nextStep(inc); got != tc.want {
				t.Errorf("nextStep = %+v, want %+v", got, tc.want)
			}
			if got := pending(inc); got != tc.want.run {
				t.Errorf("pending = %v, want %v", got, tc.want.run)
			}
		})
	}
}

// annotate sets the reinvestigate annotation, as `olorin reinvestigate` does.
func (h *harness) annotate(name, value string) {
	h.t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		inc := h.get(name)
		base := inc.DeepCopy()
		if inc.Annotations == nil {
			inc.Annotations = map[string]string{}
		}
		inc.Annotations[v1alpha1.AnnotationReinvestigate] = value
		return h.c.Patch(context.Background(), &inc, client.MergeFrom(base))
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

// awaitRun waits until the named incident's investigation is run number run
// and answers request, and for the metrics of that write.
func (h *harness) awaitRun(name string, run int, request string) *v1alpha1.Investigation {
	h.t.Helper()
	var inv *v1alpha1.Investigation
	eventually(h.t, fmt.Sprintf("run %d of %s", run, name), func() string {
		inv = h.get(name).Status.Investigation
		if inv == nil || RunOf(inv) != run || inv.Request != request {
			return fmt.Sprintf("investigation %+v", inv)
		}
		return ""
	})
	return inv
}

func (h *harness) reruns(result string) float64 {
	return testutil.ToFloat64(h.metrics.reruns.WithLabelValues(result))
}

// steady fails the test if check reports a change within d.
func steady(t *testing.T, d time.Duration, check func() string) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if msg := check(); msg != "" {
			t.Fatal(msg)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestReinvestigate: a new value of the annotation runs the investigation
// again and replaces the stored one as a whole, the assessment and triage
// included; runs are counted and stop at five.
func TestReinvestigate(t *testing.T) {
	h := newHarness(t)
	h.withTriage(troubledWorkload, troubledWorkloadRows)
	h.start()
	h.create("inc-again")
	first := h.await("inc-again").Status.Investigation
	if first.Run != 0 || first.Request != "" || len(first.Triage.Findings) == 0 {
		t.Fatalf("first investigation = %+v, want no run number, no request, findings", first)
	}
	// The assessment of the first run, as the advice controller stores it.
	h.setStatus("inc-again", func(s *v1alpha1.IncidentStatus) {
		s.Investigation.Advice = &v1alpha1.Advice{
			State: v1alpha1.AdviceNoEvidence, Model: "m", PromptRevision: "sha256:0123456789ab",
			StartedAt: metav1.NewTime(h.clock.Now()), CompletedAt: metav1.NewTime(h.clock.Now()),
		}
	})
	if h.get("inc-again").Status.Investigation.Advice == nil {
		t.Fatal("test setup: the advice was not stored")
	}

	// The workload has recovered by the second look.
	h.kube.mu.Lock()
	for k, v := range calmWorkload {
		h.kube.values[k] = v
	}
	h.kube.rows = nil
	h.kube.mu.Unlock()
	h.clock.Advance(5 * time.Minute)
	h.annotate("inc-again", "r1")
	second := h.awaitRun("inc-again", 2, "r1")

	if second.Advice != nil {
		t.Errorf("the first run's assessment survived the re-run: %+v", second.Advice)
	}
	if !second.StartedAt.After(first.StartedAt.Time) || !second.Window.End.After(first.Window.End.Time) {
		t.Errorf("second run started %v over a window to %v; want both later than the first's", second.StartedAt, second.Window.End)
	}
	if second.Outcome != v1alpha1.OutcomeComplete || len(second.Evidence) != len(playbookOrder) || second.Decision == nil {
		t.Errorf("second run = %+v, want a whole investigation", second)
	}
	if second.Triage == nil || len(second.Triage.Records) != len(first.Triage.Records) || second.Triage.Findings != nil {
		t.Errorf("second triage = %+v, want new records and no findings", second.Triage)
	}
	eventually(t, "the re-run's metrics", func() string {
		if got := h.reruns(rerunStarted); got != 1 {
			return fmt.Sprintf("reruns{started} = %v, want 1", got)
		}
		return ""
	})
	if got := h.written(); got != 2 {
		t.Errorf("investigations counted = %v, want 2", got)
	}

	// The same value again, or the annotation rewritten with it, is no request.
	calls := h.kube.callCount()
	h.annotate("inc-again", "r1")
	h.updateSpec("inc-again", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(h.clock.Now()) })
	steady(t, 500*time.Millisecond, func() string {
		if got := h.kube.callCount(); got != calls {
			return fmt.Sprintf("kubernetes calls went from %d to %d: a repeated token ran the investigation", calls, got)
		}
		return ""
	})

	// Runs three to five.
	for run := 3; run <= v1alpha1.MaxInvestigationRuns; run++ {
		token := fmt.Sprintf("r%d", run-1)
		h.annotate("inc-again", token)
		h.awaitRun("inc-again", run, token)
	}
	// A sixth is refused: nothing is read, it is counted once.
	calls = h.kube.callCount()
	h.annotate("inc-again", "r5")
	eventually(t, "the refusal", func() string {
		if got := h.reruns(rerunLimit); got != 1 {
			return fmt.Sprintf("reruns{limit} = %v, want 1", got)
		}
		return ""
	})
	// More events for the same refused value are not counted again.
	h.updateSpec("inc-again", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(h.clock.Now().Add(time.Second)) })
	steady(t, 500*time.Millisecond, func() string {
		if got := h.kube.callCount(); got != calls {
			return fmt.Sprintf("kubernetes calls went from %d to %d past the limit", calls, got)
		}
		if got := h.reruns(rerunLimit); got != 1 {
			return fmt.Sprintf("reruns{limit} = %v, want 1", got)
		}
		return ""
	})
	last := h.get("inc-again").Status.Investigation
	if RunOf(last) != v1alpha1.MaxInvestigationRuns || last.Request != "r4" {
		t.Errorf("investigation = run %d answering %q, want run %d answering r4", RunOf(last), last.Request, v1alpha1.MaxInvestigationRuns)
	}
	if got := h.reruns(rerunStarted); got != float64(v1alpha1.MaxInvestigationRuns-1) {
		t.Errorf("reruns{started} = %v, want %d", got, v1alpha1.MaxInvestigationRuns-1)
	}
	if got := h.reruns(rerunInvalid); got != 0 {
		t.Errorf("reruns{invalid} = %v, want 0", got)
	}
}

// TestReinvestigateInvalid: a value that is not a token starts nothing and is
// counted once per value.
func TestReinvestigateInvalid(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.create("inc-invalid")
	h.await("inc-invalid")
	calls := h.kube.callCount()

	for i, value := range []string{"two words", strings.Repeat("x", v1alpha1.MaxRequestLength+1), "ż"} {
		h.annotate("inc-invalid", value)
		eventually(t, "the refusal of "+value, func() string {
			if got := h.reruns(rerunInvalid); got != float64(i+1) {
				return fmt.Sprintf("reruns{invalid} = %v, want %d", got, i+1)
			}
			return ""
		})
	}
	h.updateSpec("inc-invalid", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(h.clock.Now().Add(time.Second)) })
	steady(t, 500*time.Millisecond, func() string {
		inv := h.get("inc-invalid").Status.Investigation
		if got := h.kube.callCount(); got != calls || inv.Run != 0 || inv.Request != "" {
			return fmt.Sprintf("an invalid token ran the investigation: %d calls, %+v", got, inv)
		}
		if got := h.reruns(rerunInvalid); got != 3 {
			return fmt.Sprintf("reruns{invalid} = %v, want 3", got)
		}
		return ""
	})
	if got := h.reruns(rerunStarted) + h.reruns(rerunLimit); got != 0 {
		t.Errorf("reruns started or limited = %v, want 0", got)
	}

	// A valid one after that is honoured.
	h.annotate("inc-invalid", "ok")
	h.awaitRun("inc-invalid", 2, "ok")
}

// TestFirstRunStoresTheAnnotation: an Incident that already carries the
// annotation is investigated once, and that investigation answers the value.
func TestFirstRunStoresTheAnnotation(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.create("inc-annotated", func(inc *v1alpha1.Incident) {
		inc.Annotations = map[string]string{v1alpha1.AnnotationReinvestigate: "r1700000000"}
	})
	h.create("inc-annotated-badly", func(inc *v1alpha1.Incident) {
		inc.Annotations = map[string]string{v1alpha1.AnnotationReinvestigate: "not a token"}
	})
	inv := h.await("inc-annotated").Status.Investigation
	bad := h.await("inc-annotated-badly").Status.Investigation

	if inv.Run != 0 || inv.Request != "r1700000000" {
		t.Errorf("investigation = run %d answering %q, want the first answering the annotation", inv.Run, inv.Request)
	}
	if bad.Run != 0 || bad.Request != "" {
		t.Errorf("investigation = run %d answering %q, want the first answering nothing", bad.Run, bad.Request)
	}
	calls := h.kube.callCount()
	h.updateSpec("inc-annotated", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(h.clock.Now().Add(time.Second)) })
	h.updateSpec("inc-annotated-badly", func(s *v1alpha1.IncidentSpec) { s.LastReceivedAt = metav1.NewTime(h.clock.Now().Add(time.Second)) })
	steady(t, 500*time.Millisecond, func() string {
		if got := h.kube.callCount(); got != calls {
			return fmt.Sprintf("kubernetes calls went from %d to %d: an incident ran twice", calls, got)
		}
		return ""
	})
	if got := h.written(); got != 2 {
		t.Errorf("investigations counted = %v, want 2", got)
	}
	if got := h.reruns(rerunStarted); got != 0 {
		t.Errorf("reruns{started} = %v, want 0", got)
	}
	if got := h.reruns(rerunInvalid); got != 1 {
		t.Errorf("reruns{invalid} = %v, want 1 (the value that is not a token)", got)
	}
}

// TestReinvestigateNotFiring: the annotation on a resolved Incident starts
// nothing and is not counted.
func TestReinvestigateNotFiring(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.create("inc-over")
	h.await("inc-over")
	h.resolve("inc-over")
	calls := h.kube.callCount()
	h.annotate("inc-over", "r1")
	steady(t, 500*time.Millisecond, func() string {
		if inv := h.get("inc-over").Status.Investigation; h.kube.callCount() != calls || inv.Run != 0 || inv.Request != "" {
			return fmt.Sprintf("a resolved incident was investigated again: %+v", inv)
		}
		return ""
	})
	if got := h.reruns(rerunStarted) + h.reruns(rerunLimit) + h.reruns(rerunInvalid); got != 0 {
		t.Errorf("reruns counted = %v, want 0", got)
	}
}

// TestReinvestigateRacesTheAssessment: the advice controller writes the
// assessment of run one while run two's reads are under way. The re-run's
// write is refused as a conflict, the run is made again, and the stored
// second investigation carries no assessment of the first.
func TestReinvestigateRacesTheAssessment(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	rerunPatches := 0
	h.client = func(c client.WithWatch) client.Client {
		return interceptor.NewClient(c, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				inc := obj.(*v1alpha1.Incident)
				mu.Lock()
				first := false
				if inc.Status.Investigation != nil && inc.Status.Investigation.Run > 1 {
					rerunPatches++
					first = rerunPatches == 1
				}
				mu.Unlock()
				if first {
					// Another writer gets in between the controller's read and its write.
					var stored v1alpha1.Incident
					if err := h.c.Get(ctx, client.ObjectKeyFromObject(inc), &stored); err != nil {
						return err
					}
					base := stored.DeepCopy()
					stored.Status.Investigation.Advice = &v1alpha1.Advice{
						State: v1alpha1.AdviceNoEvidence, Model: "m", PromptRevision: "sha256:0123456789ab",
						StartedAt: metav1.NewTime(h.clock.Now()), CompletedAt: metav1.NewTime(h.clock.Now()),
					}
					if err := h.c.Status().Patch(ctx, &stored, client.MergeFrom(base)); err != nil {
						return err
					}
				}
				return c.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
		})
	}
	h.start()
	h.create("inc-race")
	h.await("inc-race")
	calls := h.kube.callCount()
	h.annotate("inc-race", "r1")
	inv := h.awaitRun("inc-race", 2, "r1")

	if inv.Advice != nil {
		t.Errorf("run two carries the assessment of run one: %+v", inv.Advice)
	}
	mu.Lock()
	patches := rerunPatches
	mu.Unlock()
	if patches != 2 {
		t.Errorf("re-run status patches = %d, want 2 (a conflict, then the write)", patches)
	}
	if got := h.kube.callCount() - calls; got != 2 {
		t.Errorf("kubernetes calls for the re-run = %d, want 2 (the run was made again)", got)
	}
	eventually(t, "the re-run's metrics", func() string {
		if got := h.reruns(rerunStarted); got != 1 {
			return fmt.Sprintf("reruns{started} = %v, want 1", got)
		}
		return ""
	})
	if got := h.written(); got != 2 {
		t.Errorf("investigations counted = %v, want 2 (the refused write is not one)", got)
	}
}

// crdWithout is the chart's Incident CRD with fields removed from the schema
// of status.investigation: what a cluster has when the CRD of an earlier
// version was left in place.
func crdWithout(t *testing.T, fields ...string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := chartCRD(t)
	for i := range crd.Spec.Versions {
		status := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"]
		inv := status.Properties["investigation"]
		for _, f := range fields {
			if _, ok := inv.Properties[f]; !ok {
				t.Fatalf("test setup: the generated CRD has no status.investigation.%s", f)
			}
			delete(inv.Properties, f)
		}
		status.Properties["investigation"] = inv
		crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"] = status
	}
	return crd
}

// TestOldCRDDropsNewFields: a CRD from before triage and re-investigation
// stores the investigation without them. The write succeeds; the run must
// fail with the error that says how to fix it and must not be counted.
func TestOldCRDDropsNewFields(t *testing.T) {
	cfg, c := envWithCRD(t, crdWithout(t, "triage", "run", "request"))
	know, err := LoadKnowledge("testdata/knowledge")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, rest: cfg, c: c, ns: testenv.Namespace(t, c), clock: &clock{t: clockStart},
		cfg: newHarnessConfig(), know: know,
		prom: &stub{name: evidence.SourcePrometheus, values: healthy},
		kube: &stub{name: evidence.SourceKubernetes, values: healthy},
	}
	reconciler := func(triage bool) *Reconciler {
		conf := newHarnessConfig()
		if triage {
			conf.Triage = &config.Triage{}
		}
		r := &Reconciler{
			Client: h.c, reader: h.c, Config: conf, Knowledge: h.know,
			Sources: map[string]evidence.LiveSource{evidence.SourcePrometheus: h.prom, evidence.SourceKubernetes: h.kube},
			Now:     h.clock.Now, Metrics: NewMetrics(prometheus.NewRegistry()),
		}
		h.metrics = r.Metrics
		return r
	}
	reconcile := func(r *Reconciler, name string) error {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: h.ns, Name: name}})
		return err
	}
	wantOldCRD := func(t *testing.T, err error, field string) {
		t.Helper()
		if !errors.Is(err, ErrOldCRD) {
			t.Fatalf("Reconcile: %v, want ErrOldCRD", err)
		}
		for _, want := range []string{field, "kubectl apply --server-side -f charts/olorin/crds/"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
		if got := h.written(); got != 0 {
			t.Errorf("investigations counted = %v, want 0", got)
		}
	}

	t.Run("triage", func(t *testing.T) {
		h.create("inc-old-triage")
		wantOldCRD(t, reconcile(reconciler(true), "inc-old-triage"), "status.investigation.triage")
		if inv := h.get("inc-old-triage").Status.Investigation; inv == nil || inv.Triage != nil {
			t.Fatalf("test setup: stored investigation %+v, want one without triage", inv)
		}
	})
	t.Run("request", func(t *testing.T) {
		h.create("inc-old-request", func(inc *v1alpha1.Incident) {
			inc.Annotations = map[string]string{v1alpha1.AnnotationReinvestigate: "r1"}
		})
		wantOldCRD(t, reconcile(reconciler(false), "inc-old-request"), "status.investigation.request")
	})
	t.Run("run", func(t *testing.T) {
		h.create("inc-old-run")
		r := reconciler(false)
		if err := reconcile(r, "inc-old-run"); err != nil {
			t.Fatalf("first run: %v", err)
		}
		if got := h.written(); got != 1 {
			t.Fatalf("investigations counted = %v, want 1: nothing of the first run is lost", got)
		}
		h.annotate("inc-old-run", "r1")
		r = reconciler(false)
		wantOldCRD(t, reconcile(r, "inc-old-run"), "status.investigation.run")
		if got := testutil.ToFloat64(r.Metrics.reruns.WithLabelValues(rerunStarted)); got != 0 {
			t.Errorf("reruns{started} = %v, want 0", got)
		}
	})
}
