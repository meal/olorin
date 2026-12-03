package operator

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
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
func run(t *testing.T, restCfg *rest.Config, ns string, cfg *config.Config, leaderElect bool) (string, *testManager) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(restCfg, Options{
		Namespace: ns, Config: cfg, Listener: lis,
		MetricsAddr: "0", HealthAddr: "",
		LeaderElect:        leaderElect,
		Registerer:         prometheus.NewRegistry(),
		SkipNameValidation: true,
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

	if code := post(t, url, fixture(t, "resolved")); code != http.StatusOK {
		t.Fatalf("resolved: status %d, want 200", code)
	}
	awaitPhase(t, c, ns, name, v1alpha1.PhaseResolved)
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
