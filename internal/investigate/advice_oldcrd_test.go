package investigate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/testenv"
)

// releasedCRD is the Incident CRD as release 0.3.0 shipped it, unedited
// (testdata/incident-crd-0.3.0.yaml): what a cluster has when the chart was
// upgraded and the CRD was not applied. A CRD derived from the current one by
// deleting fields keeps every limit the current one has; this one does not.
func releasedCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "incident-crd-0.3.0.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(b, &crd); err != nil {
		t.Fatal(err)
	}
	return &crd
}

// applyChartCRD replaces the installed Incident CRD with the chart's, as the
// command ErrOldCRD names does.
func applyChartCRD(t *testing.T, cfg *rest.Config) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	crds, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	current := chartCRD(t)
	var installed apiextensionsv1.CustomResourceDefinition
	if err := crds.Get(context.Background(), client.ObjectKey{Name: current.Name}, &installed); err != nil {
		t.Fatal(err)
	}
	installed.Spec = current.Spec
	if err := crds.Update(context.Background(), &installed); err != nil {
		t.Fatal(err)
	}
}

// oldCRDAgent is an API server with crd as its Incident CRD, one firing
// Incident holding the investigation of a scenario, and the agent's advice
// controller as often as a test wants one: each call of operator is a new
// process, which remembers nothing.
type oldCRDAgent struct {
	rest     *rest.Config
	c        client.Client
	req      ctrl.Request
	operator func() *AdviceReconciler
}

func newOldCRDAgent(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition, name, scenario string, model *scripted) *oldCRDAgent {
	t.Helper()
	restCfg, c := envWithCRD(t, crd)
	know, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	ns := testenv.Namespace(t, c)
	m := newModel(t, model)
	s := loadScenario(t, scenario)
	inc := &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: v1alpha1.IncidentSpec{
			Source: sourceName, Cluster: "demo", Environment: s.Alert.Environment, AlertName: s.Alert.Name, Service: s.Alert.Service,
			Fingerprint: name, StartsAt: metav1.NewTime(captureEnd.Add(-10 * time.Minute)), State: v1alpha1.StateFiring,
			FirstReceivedAt: metav1.NewTime(captureEnd), LastReceivedAt: metav1.NewTime(captureEnd),
		},
	}
	if err := c.Create(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	inc.Status.Investigation = scenarioInvestigation(t, know, scenario, ns)
	if err := c.Status().Update(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	cfg := configIn(ns)
	cfg.Advisor = &config.Advisor{Agent: &config.Agent{MaxRounds: 3, MaxReads: 6}}
	values := agentValues()
	values["database.connection_headroom"] = 3
	return &oldCRDAgent{
		rest: restCfg, c: c, req: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inc)},
		operator: func() *AdviceReconciler {
			return &AdviceReconciler{
				Client: c, reader: c, Config: cfg, Knowledge: know,
				Sources: map[string]evidence.LiveSource{
					evidence.SourcePrometheus: &stub{name: evidence.SourcePrometheus, values: values},
					evidence.SourceKubernetes: &stub{name: evidence.SourceKubernetes, values: values},
				},
				Advisor: &advisor.Client{URL: m.URL, Model: "scripted"},
				Now:     time.Now, Metrics: NewMetrics(prometheus.NewRegistry()),
			}
		},
	}
}

func (o *oldCRDAgent) advice(t *testing.T) *v1alpha1.Advice {
	t.Helper()
	var stored v1alpha1.Incident
	if err := o.c.Get(context.Background(), o.req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	return stored.Status.Investigation.Advice
}

// TestAgentMoreReadsThanTheOldCRDTakes: the 0.3.0 CRD takes five reads in an
// assessment and the agent's default is six. The API server refuses such an
// assessment outright, so there is no pruned mode to notice: the refusal
// itself is reported as the old CRD, with the command that fixes it, the
// model is asked once, and the kept assessment is stored once the CRD has
// been replaced.
func TestAgentMoreReadsThanTheOldCRDTakes(t *testing.T) {
	model := &scripted{plans: []string{
		`{"reads":["queue.enqueue_rate","queue.dequeue_rate","worker.ready_replicas"],"done":false}`,
		`{"reads":["worker.busy_ratio","worker.busy_workers","database.connection_headroom"],"done":true}`,
	}, conclude: `{"hypotheses":[{"text":"The queue is growing.","evidence":["E1"],"confidence":"medium"}],"ruledOut":[]}`}
	o := newOldCRDAgent(t, releasedCRD(t), "inc-six", "no-procedure", model)
	r := o.operator()
	for i := range 3 {
		_, err := r.Reconcile(context.Background(), o.req)
		if !errors.Is(err, ErrOldCRD) {
			t.Fatalf("reconcile %d: %v, want ErrOldCRD", i+1, err)
		}
		for _, want := range []string{"status.investigation.advice.reads", "kubectl apply --server-side"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("reconcile %d: error %q does not name %q", i+1, err, want)
			}
		}
	}
	wantSteps := []string{advisor.StepPlan, advisor.StepPlan, advisor.StepConclude}
	if got := model.steps(); !slices.Equal(got, wantSteps) {
		t.Errorf("model requests = %v, want one assessment", got)
	}
	if adv := o.advice(t); adv != nil {
		t.Errorf("stored advice = %+v, want none: the API server refused it", adv)
	}

	applyChartCRD(t, o.rest)
	// The API server takes a moment to serve the new schema.
	eventually(t, "the kept assessment stored", func() string {
		if _, err := r.Reconcile(context.Background(), o.req); err != nil {
			return err.Error()
		}
		return ""
	})
	adv := o.advice(t)
	if adv == nil || adv.Mode != v1alpha1.AdviceModeAgent || len(adv.Reads) != 6 {
		t.Fatalf("stored advice = %+v, want the agent's with its six reads", adv)
	}
	if got := model.steps(); !slices.Equal(got, wantSteps) {
		t.Errorf("model requests = %v, want no second assessment", got)
	}
	if got := testutil.ToFloat64(r.Metrics.assessments.WithLabelValues("Complete")); got != 1 {
		t.Errorf("assessments counted = %v, want 1", got)
	}
}

// TestAgentPrunedAdviceSurvivesARestart: an old CRD stored an agent's
// assessment without its mode and the operator restarted, so nothing is kept
// in memory. What is stored still shows it (the agent's prompt revision, no
// mode): the old CRD is reported on every reconcile without asking the model,
// and once the CRD has been replaced the Incident is assessed again and the
// whole assessment stored.
func TestAgentPrunedAdviceSurvivesARestart(t *testing.T) {
	model := &scripted{
		plans: []string{`{"reads":[],"done":true}`, `{"reads":[],"done":true}`},
		conclude: `{"hypotheses":[{"text":"The queue is growing.","evidence":["E1"],"confidence":"medium"}],` +
			`"ruledOut":[{"text":"The workers are idle.","evidence":["E1"]}]}`,
	}
	o := newOldCRDAgent(t, stage4CRD(t), "inc-restart", "a-scale", model)
	if _, err := o.operator().Reconcile(context.Background(), o.req); !errors.Is(err, ErrOldCRD) {
		t.Fatalf("before the restart: %v, want ErrOldCRD", err)
	}
	once := []string{advisor.StepPlan, advisor.StepConclude}
	if got := model.steps(); !slices.Equal(got, once) {
		t.Fatalf("model requests = %v, want one assessment", got)
	}

	restarted := o.operator()
	for i := range 3 {
		_, err := restarted.Reconcile(context.Background(), o.req)
		if !errors.Is(err, ErrOldCRD) {
			t.Fatalf("after the restart, reconcile %d: %v, want ErrOldCRD", i+1, err)
		}
		if !strings.Contains(err.Error(), "status.investigation.advice.mode") {
			t.Errorf("after the restart, reconcile %d: error %q does not name the field", i+1, err)
		}
	}
	if got := model.steps(); !slices.Equal(got, once) {
		t.Errorf("model requests = %v, want none while the CRD is old", got)
	}
	if adv := o.advice(t); adv == nil || adv.Mode != "" {
		t.Fatalf("test setup: stored advice = %+v, want one without its mode", adv)
	}

	applyChartCRD(t, o.rest)
	eventually(t, "the assessment made again and stored whole", func() string {
		if _, err := restarted.Reconcile(context.Background(), o.req); err != nil {
			return err.Error()
		}
		return ""
	})
	adv := o.advice(t)
	if adv == nil || adv.Mode != v1alpha1.AdviceModeAgent || adv.Rounds != 1 || len(adv.RuledOut) != 1 ||
		len(adv.Hypotheses) != 1 || adv.Hypotheses[0].Confidence != v1alpha1.ConfidenceMedium {
		t.Fatalf("stored advice = %+v, want the whole agent assessment", adv)
	}
	if got := model.steps(); !slices.Equal(got, slices.Concat(once, once)) {
		t.Errorf("model requests = %v, want exactly one more assessment", got)
	}
	if got := testutil.ToFloat64(restarted.Metrics.assessments.WithLabelValues("Complete")); got != 1 {
		t.Errorf("assessments counted = %v, want 1", got)
	}
	// Nothing is left to do, for this process or the next.
	for _, r := range []*AdviceReconciler{restarted, o.operator()} {
		if _, err := r.Reconcile(context.Background(), o.req); err != nil {
			t.Errorf("reconcile of the stored assessment: %v", err)
		}
	}
	if got := model.steps(); !slices.Equal(got, slices.Concat(once, once)) {
		t.Errorf("model requests = %v, want no third assessment", got)
	}
}
