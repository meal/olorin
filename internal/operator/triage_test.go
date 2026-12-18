package operator

import (
	"context"
	"net/http"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/incidents"
	"github.com/meal/olorin/internal/collect/prom"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/incident"
	"github.com/meal/olorin/internal/testenv"
)

// TestPrometheusSource: the configured Prometheus is asked with its token and
// its CA bundle; without the block the source is disabled.
func TestPrometheusSource(t *testing.T) {
	if _, ok := prometheusSource(&config.Config{}).(evidence.DisabledSource); !ok {
		t.Errorf("without evidence.prometheus: %T, want a disabled source", prometheusSource(&config.Config{}))
	}
	cfg := &config.Config{Prometheus: &config.Prometheus{
		URL: "https://prometheus.internal:9090", TokenFile: "/etc/olorin/tokens/prometheus", CAFile: "/etc/olorin/ca/ca.crt",
	}}
	src, ok := prometheusSource(cfg).(*prom.Source)
	if !ok {
		t.Fatalf("source is %T, want *prom.Source (it holds a lock and is never copied)", prometheusSource(cfg))
	}
	if src.URL != cfg.Prometheus.URL || src.TokenFile != cfg.Prometheus.TokenFile || src.CAFile != "/etc/olorin/ca/ca.crt" {
		t.Errorf("source = %q, %q, %q; want the configured address, token file and CA bundle", src.URL, src.TokenFile, src.CAFile)
	}
}

// TestAdvisorClient: the model client gets the CA bundle and the reasoning
// level of each step; the agent's level only with the agent block.
func TestAdvisorClient(t *testing.T) {
	a := &config.Advisor{URL: "https://model.internal/v1", Model: "m", TokenFile: "/etc/olorin/tokens/advisor", CAFile: "/etc/olorin/ca/ca.crt"}
	a.Reasoning.Reads, a.Reasoning.Hypotheses = "low", "high"
	c := advisorClient(a)
	if c.URL != a.URL || c.Model != "m" || c.TokenFile != a.TokenFile || c.CAFile != "/etc/olorin/ca/ca.crt" {
		t.Errorf("client = %+v, want the configured address, model, token file and CA bundle", c)
	}
	if c.Reasoning.Reads != "low" || c.Reasoning.Hypotheses != "high" || c.Reasoning.Agent != "" {
		t.Errorf("reasoning = %+v, want low, high and none for the agent", c.Reasoning)
	}
	a.Agent = &config.Agent{MaxRounds: 3, MaxReads: 6, Reasoning: "medium"}
	if got := advisorClient(a).Reasoning.Agent; got != "medium" {
		t.Errorf("agent reasoning = %q, want medium", got)
	}
}

// TestLogReaderOnlyWithTriageLogs: nothing that could read pods/log exists
// unless triage.logs is configured.
func TestLogReaderOnlyWithTriageLogs(t *testing.T) {
	restCfg := &rest.Config{Host: "http://127.0.0.1:1"}
	pods := fake.NewClientBuilder().Build()
	for name, cfg := range map[string]*config.Config{
		"no triage":           {},
		"triage without logs": {Triage: &config.Triage{}},
	} {
		if read, err := logReader(cfg, restCfg, pods); err != nil || read != nil {
			t.Errorf("%s: logReader = %v, %v; want none", name, read != nil, err)
		}
	}
	cfg := &config.Config{Triage: &config.Triage{Logs: &config.TriageLogs{TailLines: 50}}}
	if read, err := logReader(cfg, restCfg, pods); err != nil || read == nil {
		t.Errorf("with triage.logs: logReader = %v, %v; want a reader", read != nil, err)
	}
	if _, err := logReader(cfg, &rest.Config{Host: "http://127.0.0.1:1", QPS: 1, Burst: -1}, pods); err == nil {
		t.Error("a rest config no client can be built from was accepted")
	}
}

// TestIncidentStore: the incident-store source of an Incident reads with the
// given reader and clock and counts for that Incident.
func TestIncidentStore(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC) }
	reader := fake.NewClientBuilder().Build()
	inc := &v1alpha1.Incident{ObjectMeta: metav1.ObjectMeta{Namespace: "olorin", Name: "one"}}
	src, ok := incidentStore(reader, now)(inc).(*incidents.Source)
	if !ok || src.Reader != reader || src.Incident != inc || !src.Now().Equal(now()) {
		t.Errorf("source = %+v, want one for the Incident with the reader and the clock", src)
	}
}

// TestOperatorTriages posts a firing alert to an operator with triage and
// log reading on. The workload has fewer ready replicas than desired and a
// restarted container, so the built-in reads come from the API server, the
// counts of earlier episodes from the incident store, and a log read is
// tried. envtest runs no kubelet, so that read cannot succeed: the excerpt
// names the container and is not available.
func TestOperatorTriages(t *testing.T) {
	_, restCfg, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)
	workloads := demoWorkload(t, c)
	deployment := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: workloads, Name: "demo-worker"}, deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status.ReadyReplicas = 1
	if err := c.Status().Update(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: workloads, Name: "demo-worker-6d4-abcde", Labels: map[string]string{"app": "demo-worker"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "w", Image: "example.invalid/w:1"}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "w", Image: "example.invalid/w:1", ImageID: "example.invalid/w@sha256:0", RestartCount: 3,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		}},
	}
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}

	cfg := testConfig(t)
	cfg.Sources[0].Services = []config.Service{{Name: "demo-worker", Namespace: workloads, Deployment: "demo-worker"}}
	cfg.Triage = &config.Triage{Logs: &config.TriageLogs{TailLines: 50}}
	url, _ := run(t, restCfg, ns, cfg, false, testKnowledge(t, workloads+"/demo-worker"))
	if code := post(t, url, fixture(t, "firing")); code != http.StatusOK {
		t.Fatalf("firing: status %d, want 200", code)
	}
	name := incident.Name(sourceName, fpDemo, time.Date(2026, 11, 30, 12, 30, 30, 0, time.UTC))
	var inv *v1alpha1.Investigation
	eventually(t, "investigation of "+name, func() string {
		var inc v1alpha1.Incident
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &inc); err != nil {
			return err.Error()
		}
		if inv = inc.Status.Investigation; inv == nil {
			return "no investigation"
		}
		return ""
	})

	if inv.Outcome != v1alpha1.OutcomePartial {
		t.Errorf("outcome = %s, want Partial, as without triage", inv.Outcome)
	}
	if inv.Triage == nil {
		t.Fatal("no triage stored")
	}
	values := map[string]string{}
	for _, r := range inv.Triage.Records {
		values[r.ID] = r.State + " " + r.Value
		if r.State == "error" {
			values[r.ID] += r.ErrorClass
		}
	}
	for id, want := range map[string]string{
		"T1": "available 2", "T2": "available 1", "T3": "available 3", "T6": "available 0",
		"T9": "missing ", "T12": "available 0", "T13": "available 0",
	} {
		if values[id] != want {
			t.Errorf("%s = %q, want %q (all records: %v)", id, values[id], want, values)
		}
	}
	var kinds []v1alpha1.FindingKind
	for _, f := range inv.Triage.Findings {
		kinds = append(kinds, f.Kind)
	}
	if len(kinds) != 2 || kinds[0] != v1alpha1.FindingCrashLoop || kinds[1] != v1alpha1.FindingReplicasNotReady {
		t.Errorf("findings = %v, want CrashLoop and ReplicasNotReady", kinds)
	}
	if len(inv.Triage.Logs) != 1 {
		t.Fatalf("logs = %+v, want one excerpt", inv.Triage.Logs)
	}
	if l := inv.Triage.Logs[0]; l.ID != "L1" || l.Pod != pod.Name || l.Container != "w" || l.State == "available" || l.Patterns != nil {
		t.Errorf("excerpt = %+v, want L1 of the restarted container, not available", l)
	}
}
