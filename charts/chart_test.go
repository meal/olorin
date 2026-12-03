// Package charts tests the Helm chart in charts/olorin.
package charts

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
	"github.com/meal/olorin/internal/operator"
	"github.com/meal/olorin/internal/receiver"
	"github.com/meal/olorin/internal/testenv"
)

const (
	release    = "olorin"
	secretName = "olorin-tokens"
	sourceName = "grafana-staging"
	token      = "test-token"
	fpDemo     = "4171c96da1dfa8ae"
	startsDemo = "2026-11-30T12:30:30Z"
	startsLate = "2026-11-30T12:33:20Z"
	deadline   = 20 * time.Second
)

func requireHelm(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not on PATH; install Helm to test the chart")
	}
}

// helm runs the helm binary and returns its stdout; a failure carries stderr.
func helm(t *testing.T, args ...string) (string, error) {
	t.Helper()
	requireHelm(t)
	cmd := exec.Command("helm", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), &helmError{err: err, stderr: stderr.String()}
	}
	return stdout.String(), nil
}

type helmError struct {
	err    error
	stderr string
}

func (e *helmError) Error() string { return e.err.Error() + ": " + e.stderr }

// render runs helm template into namespace ns with the tokens Secret set.
func render(t *testing.T, ns string, extra ...string) (string, error) {
	t.Helper()
	args := []string{"template", release, "olorin", "--namespace", ns}
	args = append(args, extra...)
	return helm(t, args...)
}

func renderOK(t *testing.T, ns string) string {
	t.Helper()
	out, err := render(t, ns, "--set", "tokens.existingSecret="+secretName)
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	return out
}

// objects decodes the YAML documents of a helm template output.
func objects(t *testing.T, rendered string) []*unstructured.Unstructured {
	t.Helper()
	var objs []*unstructured.Unstructured
	for _, doc := range strings.Split(rendered, "\n---\n") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatalf("decode rendered document: %v\n%s", err, doc)
		}
		if len(m) == 0 {
			continue
		}
		objs = append(objs, &unstructured.Unstructured{Object: m})
	}
	if len(objs) == 0 {
		t.Fatal("chart rendered no objects")
	}
	return objs
}

func ofKind(objs []*unstructured.Unstructured, kind string) *unstructured.Unstructured {
	for _, o := range objs {
		if o.GetKind() == kind {
			return o
		}
	}
	return nil
}

func TestChartLints(t *testing.T) {
	out, err := helm(t, "lint", "olorin", "--set", "tokens.existingSecret="+secretName)
	if err != nil {
		t.Fatalf("helm lint: %v\n%s", err, out)
	}
}

func TestChartHasNoClusterScopedRBAC(t *testing.T) {
	requireHelm(t)
	out := renderOK(t, "any")
	for _, kind := range []string{"ClusterRole", "ClusterRoleBinding"} {
		if strings.Contains(out, "kind: "+kind) {
			t.Errorf("rendered output contains a %s", kind)
		}
	}
	for _, o := range objects(t, out) {
		if o.GetNamespace() != "any" {
			t.Errorf("%s %s is in namespace %q, want the release namespace", o.GetKind(), o.GetName(), o.GetNamespace())
		}
	}
}

// renderedConfig loads the operator configuration the chart renders with its
// default values.
func renderedConfig(t *testing.T) *config.Config {
	t.Helper()
	requireHelm(t)
	cm := ofKind(objects(t, renderOK(t, "any")), "ConfigMap")
	if cm == nil {
		t.Fatal("chart renders no ConfigMap")
	}
	text, found, err := unstructured.NestedString(cm.Object, "data", "config.yaml")
	if err != nil || !found {
		t.Fatalf("ConfigMap has no config.yaml: found=%v err=%v", found, err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("default values do not load as an operator configuration: %v", err)
	}
	return cfg
}

func TestRenderedConfigLoads(t *testing.T) {
	cfg := renderedConfig(t)
	for _, s := range cfg.Sources {
		if !strings.HasPrefix(s.TokenFile, "/etc/olorin/tokens/") {
			t.Errorf("source %s: tokenFile %q is not under the tokens mount", s.Name, s.TokenFile)
		}
	}
}

func TestDeploymentSecurityContext(t *testing.T) {
	requireHelm(t)
	dep := ofKind(objects(t, renderOK(t, "any")), "Deployment")
	if dep == nil {
		t.Fatal("chart renders no Deployment")
	}
	// The kubelet cannot verify runAsNonRoot for a named user, so the pod
	// must carry a numeric, non-zero user of its own.
	pod, _, _ := unstructured.NestedMap(dep.Object, "spec", "template", "spec", "securityContext")
	if pod["runAsNonRoot"] != true {
		t.Errorf("pod runAsNonRoot = %v, want true", pod["runAsNonRoot"])
	}
	for _, k := range []string{"runAsUser", "runAsGroup"} {
		if id, ok := pod[k].(float64); !ok || id == 0 {
			t.Errorf("pod %s = %v, want a non-zero number", k, pod[k])
		}
	}
	containers, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("%d containers, want 1", len(containers))
	}
	sc, _, _ := unstructured.NestedMap(containers[0].(map[string]any), "securityContext")
	if sc["readOnlyRootFilesystem"] != true {
		t.Errorf("readOnlyRootFilesystem = %v, want true", sc["readOnlyRootFilesystem"])
	}
	if sc["allowPrivilegeEscalation"] != false {
		t.Errorf("allowPrivilegeEscalation = %v, want false", sc["allowPrivilegeEscalation"])
	}
}

func TestMissingSecretValueFailsRender(t *testing.T) {
	_, err := render(t, "any")
	if err == nil {
		t.Fatal("helm template without tokens.existingSecret succeeded, want a failure")
	}
	if !strings.Contains(err.Error(), "tokens.existingSecret") {
		t.Errorf("error does not name tokens.existingSecret: %v", err)
	}
}

func TestRenderedObjectsAreAccepted(t *testing.T) {
	requireHelm(t)
	_, _, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	for _, o := range objects(t, renderOK(t, ns)) {
		if err := c.Create(context.Background(), o); err != nil {
			t.Errorf("create %s %s: %v", o.GetKind(), o.GetName(), err)
		}
	}
}

// rbacUser applies the rendered ServiceAccount, Role and RoleBinding into a
// fresh namespace and returns a rest config for the ServiceAccount.
func rbacUser(t *testing.T) (ns string, admin client.Client, user *envtest.AuthenticatedUser) {
	t.Helper()
	requireHelm(t)
	env, _, admin := testenv.Start(t)
	ns = testenv.Namespace(t, admin)
	objs := objects(t, renderOK(t, ns))
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding"} {
		o := ofKind(objs, kind)
		if o == nil {
			t.Fatalf("chart renders no %s", kind)
		}
		if err := admin.Create(context.Background(), o); err != nil {
			t.Fatalf("create %s: %v", kind, err)
		}
	}
	sa := ofKind(objs, "ServiceAccount").GetName()
	user, err := env.AddUser(envtest.User{
		Name:   "system:serviceaccount:" + ns + ":" + sa,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"},
	}, nil)
	if err != nil {
		t.Fatalf("add user: %v", err)
	}
	return ns, admin, user
}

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

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "testdata", "grafana", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func post(t *testing.T, url string, body []byte) {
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
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", resp.StatusCode)
	}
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

func awaitGone(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	eventually(t, "incident "+name+" deleted", func() string {
		var inc v1alpha1.Incident
		err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &inc)
		if apierrors.IsNotFound(err) {
			return ""
		}
		return "still exists"
	})
}

func TestRoleIsSufficient(t *testing.T) {
	ns, admin, user := rbacUser(t)

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Retention:        2 * time.Second,
		MaxOpenIncidents: 50,
		Sources: []config.Source{{
			Name: sourceName, Type: "grafana", TokenFile: tokenFile,
			Cluster: "demo", Environment: "staging", ServiceLabel: "service",
			Services: []config.Service{{Name: "demo-worker", Namespace: "staging-demo"}}, StoredLabels: []string{"alertname", "service", "shard"},
		}},
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	mgr, err := operator.New(user.Config(), operator.Options{
		Namespace: ns, Config: cfg, Listener: lis, MetricsAddr: "0",
		LeaderElect: true, Now: clk.Now,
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

	url := "http://" + lis.Addr().String() + "/v1/webhooks/grafana/" + sourceName
	name := func(starts string) string {
		ts, err := time.Parse(time.RFC3339, starts)
		if err != nil {
			t.Fatal(err)
		}
		return incident.Name(sourceName, fpDemo, ts)
	}
	first, second := name(startsDemo), name(startsLate)

	post(t, url, fixture(t, "firing"))
	awaitPhase(t, admin, ns, first, v1alpha1.PhaseFiring)
	post(t, url, fixture(t, "resolved"))
	awaitPhase(t, admin, ns, first, v1alpha1.PhaseResolved)
	post(t, url, fixture(t, "refire"))
	awaitPhase(t, admin, ns, second, v1alpha1.PhaseFiring)
	awaitPhase(t, admin, ns, first, v1alpha1.PhaseResolved)

	// Retention needs the delete verb.
	clk.Advance(3 * time.Second)
	awaitGone(t, admin, ns, first)
	awaitPhase(t, admin, ns, second, v1alpha1.PhaseFiring)
}

func TestRoleIsMinimal(t *testing.T) {
	ns, admin, user := rbacUser(t)
	other := testenv.Namespace(t, admin)
	uc, err := client.New(user.Config(), client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Control: the same client may list Incidents in its own namespace, so the
	// refusals below come from the Role and not from a broken identity.
	if err := uc.List(ctx, &v1alpha1.IncidentList{}, client.InNamespace(ns)); err != nil {
		t.Fatalf("list Incidents in own namespace: %v", err)
	}

	secrets := &unstructured.UnstructuredList{}
	secrets.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "SecretList"})
	if err := uc.List(ctx, secrets, client.InNamespace(ns)); !apierrors.IsForbidden(err) {
		t.Errorf("list Secrets: err = %v, want Forbidden", err)
	}
	if err := uc.List(ctx, &v1alpha1.IncidentList{}, client.InNamespace(other)); !apierrors.IsForbidden(err) {
		t.Errorf("list Incidents in another namespace: err = %v, want Forbidden", err)
	}
}

// With the chart's default storedLabels (alertname, service), an alert rule
// whose name is free text is stored.
func TestDefaultConfigStoresFreeTextAlertName(t *testing.T) {
	cfg := renderedConfig(t)
	_, _, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	src := &cfg.Sources[0]
	if got := strings.Join(src.StoredLabels, ","); got != "alertname,service" {
		t.Fatalf("default storedLabels = %s, want alertname,service", got)
	}
	src.TokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(src.TokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &receiver.Receiver{
		Client: c, Namespace: ns, Config: cfg, Now: time.Now,
		Metrics: receiver.NewMetrics(prometheus.NewRegistry()),
	}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	var p map[string]any
	if err := json.Unmarshal(fixture(t, "firing"), &p); err != nil {
		t.Fatal(err)
	}
	a := p["alerts"].([]any)[0].(map[string]any)
	labels := a["labels"].(map[string]any)
	labels["alertname"], labels["service"] = "High queue age", src.Services[0].Name
	body, err := json.Marshal(map[string]any{"alerts": []any{a}})
	if err != nil {
		t.Fatal(err)
	}
	post(t, srv.URL+"/v1/webhooks/grafana/"+src.Name, body)

	starts, err := time.Parse(time.RFC3339, a["startsAt"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var inc v1alpha1.Incident
	key := client.ObjectKey{Namespace: ns, Name: incident.Name(src.Name, a["fingerprint"].(string), starts)}
	if err := c.Get(context.Background(), key, &inc); err != nil {
		t.Fatalf("incident not stored: %v", err)
	}
	if inc.Spec.AlertName != "High queue age" || inc.Spec.Labels["alertname"] != "High queue age" {
		t.Errorf("alertName = %q, labels = %v", inc.Spec.AlertName, inc.Spec.Labels)
	}
}
