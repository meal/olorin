package operator

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/testenv"
)

const (
	sourceName = "grafana-staging"
	token      = "test-token"
	fpDemo     = "4171c96da1dfa8ae"
	startsDemo = "2026-11-30T12:30:30Z"
	deadline   = 20 * time.Second
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &config.Config{
		Retention:        time.Hour,
		MaxOpenIncidents: 50,
		Sources: []config.Source{{
			Name: sourceName, Type: "grafana", TokenFile: tokenFile,
			Cluster: "demo", Environment: "staging", ServiceLabel: "service",
			Services: []config.Service{{Name: "demo-worker", Namespace: "staging-demo"}}, StoredLabels: []string{"alertname", "service", "shard"},
		}},
	}
}

// run starts an operator on its own webhook listener and returns the webhook
// URL and the manager, which is stopped when the test ends.
func run(t *testing.T, restCfg *rest.Config, ns string, cfg *config.Config, leaderElect bool, knowledge ...*investigate.Knowledge) (string, *testManager) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		Namespace: ns, Config: cfg, Listener: lis,
		MetricsAddr: "0", HealthAddr: "",
		LeaderElect:        leaderElect,
		Registerer:         prometheus.NewRegistry(),
		SkipNameValidation: true,
	}
	if len(knowledge) > 0 {
		opts.Knowledge = knowledge[0]
	}
	mgr, err := New(restCfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
	return "http://" + lis.Addr().String() + "/v1/webhooks/grafana/" + sourceName, &testManager{mgr}
}

type testManager struct{ ctrl.Manager }

func (m *testManager) isLeader() bool {
	select {
	case <-m.Elected():
		return true
	default:
		return false
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "grafana", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func post(t *testing.T, url string, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

func TestOperatorEndToEnd(t *testing.T) {
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	url, _ := run(t, restCfg, ns, testConfig(t), false)

	if code := post(t, url, fixture(t, "firing")); code != http.StatusOK {
		t.Fatalf("firing: status %d, want 200", code)
	}
	name := incident.Name(sourceName, fpDemo, time.Date(2026, 11, 30, 12, 30, 30, 0, time.UTC))
	awaitPhase(t, c, ns, name, v1alpha1.PhaseFiring)

	// Without knowledge no investigation is ever written.
	end := time.Now().Add(time.Second)
	for time.Now().Before(end) {
		var inc v1alpha1.Incident
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &inc); err != nil {
			t.Fatal(err)
		}
		if inc.Status.Investigation != nil {
			t.Fatalf("investigation written without knowledge: %+v", inc.Status.Investigation)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if code := post(t, url, fixture(t, "resolved")); code != http.StatusOK {
		t.Fatalf("resolved: status %d, want 200", code)
	}
	awaitPhase(t, c, ns, name, v1alpha1.PhaseResolved)
}

// testKnowledge writes the investigation test knowledge into a fresh
// directory with the playbook's action target set to target.
func testKnowledge(t *testing.T, target string) *investigate.Knowledge {
	t.Helper()
	src := filepath.Join("..", "investigate", "testdata", "knowledge")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "playbooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(string) string{
		"queries.yaml": func(s string) string { return s },
		filepath.Join("playbooks", "test.worker-capacity.yaml"): func(s string) string {
			return strings.Replace(s, "target: staging-demo/demo-worker", "target: "+target, 1)
		},
	} {
		b, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(edit(string(b))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	k, err := investigate.LoadKnowledge(dir)
	if err != nil {
		t.Fatal(err)
	}
	if k.Playbooks[0].Action.Target != target {
		t.Fatalf("test setup: action target %q, want %q", k.Playbooks[0].Action.Target, target)
	}
	return k
}

// TestOperatorInvestigates posts a firing alert to an operator with knowledge.
// The workload lives in a namespace the manager's cache does not cover, so
// the Kubernetes reads only succeed through an uncached reader.
// demoWorkload creates demo-worker in a namespace of its own with two ready
// replicas and returns the namespace.
func demoWorkload(t *testing.T, c client.Client) string {
	t.Helper()
	ctx := context.Background()
	workloads := testenv.Namespace(t, c)
	labels := map[string]string{"app": "demo-worker"}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: workloads, Name: "demo-worker"},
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
	return workloads
}

func TestOperatorInvestigates(t *testing.T) {
	_, restCfg, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)
	workloads := demoWorkload(t, c)
	ev := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: workloads, Name: "demo-worker.scaled"},
		InvolvedObject: corev1.ObjectReference{Kind: "Deployment", Namespace: workloads, Name: "demo-worker"},
		Type:           corev1.EventTypeNormal, Reason: "ScalingReplicaSet", Message: "Scaled up replica set demo-worker-6d4 to 2",
		LastTimestamp: metav1.NewTime(time.Now().Add(-time.Minute)),
	}
	if err := c.Create(ctx, ev); err != nil {
		t.Fatal(err)
	}

	cfg := testConfig(t)
	cfg.Sources[0].Services = []config.Service{{Name: "demo-worker", Namespace: workloads, Deployment: "demo-worker"}}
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
		t.Errorf("outcome = %s, want Partial", inv.Outcome)
	}
	for _, r := range inv.Evidence {
		switch r.Source {
		case "kubernetes":
			if r.State != "available" || r.Value != "2" {
				t.Errorf("%s: %+v, want available 2", r.ID, r)
			}
		default:
			if r.State != "error" || r.ErrorClass != "source_disabled" {
				t.Errorf("%s: %+v, want error/source_disabled", r.ID, r)
			}
		}
	}
	if len(inv.Timeline) != 1 || inv.Timeline[0].Reason != "ScalingReplicaSet" || inv.Timeline[0].Object != "Deployment/demo-worker" {
		t.Errorf("timeline = %+v, want the Deployment's event", inv.Timeline)
	}
	if inv.Decision == nil || inv.Decision.Kind != "query" {
		t.Errorf("decision = %+v, want a query", inv.Decision)
	}
}

func TestHealthEndpoints(t *testing.T) {
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	healthAddr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(restCfg, Options{
		Namespace: ns, Config: testConfig(t), Listener: lis,
		MetricsAddr: "0", HealthAddr: healthAddr,
		Registerer: prometheus.NewRegistry(), SkipNameValidation: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})

	hook := "http://" + lis.Addr().String() + "/v1/webhooks/grafana/" + sourceName
	if code := post(t, hook, fixture(t, "firing")); code != http.StatusOK {
		t.Fatalf("webhook: status %d, want 200", code)
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		eventually(t, path, func() string {
			resp, err := http.Get("http://" + healthAddr + path)
			if err != nil {
				return err.Error()
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return resp.Status
			}
			return ""
		})
	}
}

func TestWebhookNotReadyBeforeListening(t *testing.T) {
	s := &webhookServer{}
	if err := s.ready(nil); err == nil {
		t.Error("ready() = nil before the server started, want an error")
	}
}

func TestReceiverServesWithoutLeadership(t *testing.T) {
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	cfg := testConfig(t)
	urlA, mgrA := run(t, restCfg, ns, cfg, true)
	urlB, mgrB := run(t, restCfg, ns, cfg, true)

	eventually(t, "one manager holds the lease", func() string {
		if mgrA.isLeader() != mgrB.isLeader() {
			return ""
		}
		return "no single leader yet"
	})
	// The follower must keep that role while both answer.
	for _, url := range []string{urlA, urlB} {
		if code := post(t, url, fixture(t, "firing")); code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", url, code)
		}
	}
	if mgrA.isLeader() == mgrB.isLeader() {
		t.Errorf("leaders: A=%v B=%v, want exactly one", mgrA.isLeader(), mgrB.isLeader())
	}
}

func awaitPhase(t *testing.T, c client.Client, ns, name string, phase v1alpha1.IncidentPhase) {
	t.Helper()
	eventually(t, "incident "+name, func() string {
		var inc v1alpha1.Incident
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &inc); err != nil {
			return err.Error()
		}
		if inc.Status.Phase != phase {
			return "phase = " + string(inc.Status.Phase) + ", want " + string(phase)
		}
		return ""
	})
}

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

// adviceRun delivers the demo alert to an operator with the test knowledge and
// cfg, waits for the investigation and returns the incident's key.
func adviceRun(t *testing.T, cfg func(*config.Config)) (client.Client, client.ObjectKey) {
	t.Helper()
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	workloads := demoWorkload(t, c)
	conf := testConfig(t)
	conf.Sources[0].Services = []config.Service{{Name: "demo-worker", Namespace: workloads, Deployment: "demo-worker"}}
	cfg(conf)
	url, _ := run(t, restCfg, ns, conf, false, testKnowledge(t, workloads+"/demo-worker"))
	if code := post(t, url, fixture(t, "firing")); code != http.StatusOK {
		t.Fatalf("firing: status %d, want 200", code)
	}
	key := client.ObjectKey{Namespace: ns, Name: incident.Name(sourceName, fpDemo, time.Date(2026, 11, 30, 12, 30, 30, 0, time.UTC))}
	eventually(t, "investigation of "+key.Name, func() string {
		var inc v1alpha1.Incident
		if err := c.Get(context.Background(), key, &inc); err != nil {
			return err.Error()
		}
		if inc.Status.Investigation == nil {
			return "no investigation"
		}
		return ""
	})
	return c, key
}

// TestOperatorAdvises: with an advisor block the advice controller runs and
// writes its result, whatever the model answers.
func TestOperatorAdvises(t *testing.T) {
	var requests atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		// No recording answers this test's decision.
		http.Error(w, "no recorded answer", http.StatusUnprocessableEntity)
	}))
	t.Cleanup(model.Close)
	c, key := adviceRun(t, func(cfg *config.Config) {
		cfg.Advisor = &config.Advisor{URL: model.URL, Model: "recorded", Budget: 10 * time.Second}
	})
	var adv *v1alpha1.Advice
	eventually(t, "advice of "+key.Name, func() string {
		var inc v1alpha1.Incident
		if err := c.Get(context.Background(), key, &inc); err != nil {
			return err.Error()
		}
		if adv = inc.Status.Investigation.Advice; adv == nil {
			return "no advice"
		}
		return ""
	})
	if adv.Model != "recorded" || adv.State != v1alpha1.AdviceFailed || adv.ErrorClass != "bad_response" {
		t.Errorf("advice = %+v, want Failed/bad_response from the configured model", adv)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("model requests = %d, want 1", got)
	}
}

// TestOperatorWithoutAdvisor: without an advisor block no advice controller
// runs; the investigation is all there is.
func TestOperatorWithoutAdvisor(t *testing.T) {
	c, key := adviceRun(t, func(*config.Config) {})
	end := time.Now().Add(time.Second)
	for time.Now().Before(end) {
		var inc v1alpha1.Incident
		if err := c.Get(context.Background(), key, &inc); err != nil {
			t.Fatal(err)
		}
		if inc.Status.Investigation.Advice != nil {
			t.Fatalf("advice written without an advisor: %+v", inc.Status.Investigation.Advice)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAdvisorRequiresKnowledge(t *testing.T) {
	cfg := testConfig(t)
	cfg.Advisor = &config.Advisor{URL: "http://127.0.0.1:1/v1", Model: "m", Budget: 10 * time.Second}
	_, err := New(&rest.Config{Host: "http://127.0.0.1:1"}, Options{Namespace: "olorin", Config: cfg})
	if err == nil || !strings.Contains(err.Error(), "advisor requires --knowledge") {
		t.Errorf("New: %v, want the advisor to require knowledge", err)
	}
}
