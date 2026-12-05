// Package charts tests the Helm chart in charts/olorin.
package charts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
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

// inNamespace returns the first object of the kind in namespace ns.
func inNamespace(objs []*unstructured.Unstructured, kind, ns string) *unstructured.Unstructured {
	for _, o := range objs {
		if o.GetKind() == kind && o.GetNamespace() == ns {
			return o
		}
	}
	return nil
}

// ofKindNamed returns every object of the kind with the name.
func ofKindNamed(objs []*unstructured.Unstructured, kind, name string) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			out = append(out, o)
		}
	}
	return out
}

const (
	targetName    = release + "-target"
	knowledgeName = release + "-knowledge"
	knowledgeDir  = "/etc/olorin/knowledge"
	playbookFile  = "test.worker-capacity.yaml"
)

// testKnowledge is the knowledge the investigation tests use.
var testKnowledge = filepath.Join("..", "internal", "investigate", "testdata", "knowledge")

// knowledgeArgs are the helm arguments that set the knowledge values from the
// files in dir, the way an installer does.
func knowledgeArgs(dir string) []string {
	return []string{
		"--set-file", "knowledge.queries=" + filepath.Join(dir, "queries.yaml"),
		"--set-file", `knowledge.playbooks.` + strings.ReplaceAll(playbookFile, ".", `\.`) + "=" + filepath.Join(dir, "playbooks", playbookFile),
	}
}

// renderWith renders into ns with the tokens Secret and the extra arguments.
func renderWith(t *testing.T, ns string, extra ...string) []*unstructured.Unstructured {
	t.Helper()
	out, err := render(t, ns, append([]string{"--set", "tokens.existingSecret=" + secretName}, extra...)...)
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	return objects(t, out)
}

// valuesFile writes values with the given sources, each a list of
// namespaces for its services, and returns its path.
func valuesFile(t *testing.T, sources ...[]string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("config:\n  retention: 168h\n  maxOpenIncidents: 500\n  sources:\n")
	for i, namespaces := range sources {
		fmt.Fprintf(&b, "    - name: src%d\n      type: grafana\n      tokenFile: /etc/olorin/tokens/src%d\n", i, i)
		b.WriteString("      cluster: demo\n      environment: staging\n      serviceLabel: service\n      services:\n")
		for j, ns := range namespaces {
			fmt.Fprintf(&b, "        - {name: svc%d-%d, namespace: %s}\n", i, j, ns)
		}
		b.WriteString("      storedLabels: [alertname]\n")
	}
	path := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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
		if o.GetNamespace() == "any" {
			continue
		}
		// Only the Role and RoleBinding for a configured service namespace
		// may lie outside the release namespace.
		if (o.GetKind() != "Role" && o.GetKind() != "RoleBinding") || o.GetName() != targetName {
			t.Errorf("%s %s is in namespace %q, want the release namespace", o.GetKind(), o.GetName(), o.GetNamespace())
		}
	}
}

// renderedConfig loads the operator configuration the chart renders with its
// default values.
func renderedConfig(t *testing.T) *config.Config {
	t.Helper()
	requireHelm(t)
	cfg, _ := loadConfig(t, objects(t, renderOK(t, "any")))
	return cfg
}

// loadConfig loads the operator configuration in the rendered ConfigMap and
// also returns its text.
func loadConfig(t *testing.T, objs []*unstructured.Unstructured) (*config.Config, string) {
	t.Helper()
	cm := ofKindNamed(objs, "ConfigMap", release)
	if len(cm) != 1 {
		t.Fatalf("chart renders %d ConfigMaps named %s, want one", len(cm), release)
	}
	text, found, err := unstructured.NestedString(cm[0].Object, "data", "config.yaml")
	if err != nil || !found {
		t.Fatalf("ConfigMap has no config.yaml: found=%v err=%v", found, err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("rendered values do not load as an operator configuration: %v\n%s", err, text)
	}
	return cfg, text
}

// TestNoAdvisorByDefault: the default values render no advisor block, so the
// operator behaves as without one.
func TestNoAdvisorByDefault(t *testing.T) {
	requireHelm(t)
	cfg, text := loadConfig(t, renderWith(t, "any", knowledgeArgs(testKnowledge)...))
	var m map[string]any
	if err := yaml.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["advisor"]; ok || cfg.Advisor != nil {
		t.Errorf("default config has an advisor block:\n%s", text)
	}
}

// TestAdvisorPassesThrough: config.advisor reaches the operator unchanged,
// including model names YAML would retype or cut if they lost their quotes (a
// number, a float in exponent form, a ": " and a " #"), and its token file
// lies in the mounted tokens Secret under the key advisor.
func TestAdvisorPassesThrough(t *testing.T) {
	requireHelm(t)
	var objs []*unstructured.Unstructured
	var want config.Advisor
	for _, model := range []string{"3.8", "1e3", "qwen: 27b", "qwen #27b"} {
		values := filepath.Join(t.TempDir(), "advisor.yaml")
		if err := os.WriteFile(values, []byte(`config:
  advisor:
    url: "http://model.internal:11434/v1"
    model: `+strconv.Quote(model)+`
    tokenFile: /etc/olorin/tokens/advisor
    budget: 2m
    reasoning:
      reads: low
      hypotheses: medium
`), 0o600); err != nil {
			t.Fatal(err)
		}
		objs = renderWith(t, "any", append([]string{"-f", values}, knowledgeArgs(testKnowledge)...)...)
		cfg, text := loadConfig(t, objs)

		want = config.Advisor{URL: "http://model.internal:11434/v1", Model: model, TokenFile: "/etc/olorin/tokens/advisor", Budget: 2 * time.Minute}
		want.Reasoning.Reads, want.Reasoning.Hypotheses = "low", "medium"
		if cfg.Advisor == nil || *cfg.Advisor != want {
			t.Errorf("model %q: Advisor = %+v, want %+v; config:\n%s", model, cfg.Advisor, want, text)
		}
	}
	var mounted bool
	for _, m := range container(t, objs)["volumeMounts"].([]any) {
		m := m.(map[string]any)
		mounted = mounted || (m["name"] == "tokens" && m["mountPath"] == filepath.Dir(want.TokenFile))
	}
	vols, _, _ := unstructured.NestedSlice(ofKind(objs, "Deployment").Object, "spec", "template", "spec", "volumes")
	var fromSecret bool
	for _, v := range vols {
		v := v.(map[string]any)
		if s, ok := v["secret"].(map[string]any); ok && v["name"] == "tokens" {
			fromSecret = s["secretName"] == secretName && s["items"] == nil
		}
	}
	if !mounted || !fromSecret {
		t.Errorf("the tokens Secret %s is not mounted whole at %s (mounted %v, from the Secret %v)",
			secretName, filepath.Dir(want.TokenFile), mounted, fromSecret)
	}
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
	ns, target := testenv.Namespace(t, c), testenv.Namespace(t, c)
	args := append([]string{"-f", valuesFile(t, []string{target})}, knowledgeArgs(testKnowledge)...)
	objs := renderWith(t, ns, args...)
	if ofKindNamed(objs, "ConfigMap", knowledgeName) == nil {
		t.Fatal("chart renders no knowledge ConfigMap")
	}
	for _, o := range objs {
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
		o := inNamespace(objs, kind, ns)
		if o == nil {
			t.Fatalf("chart renders no %s in the release namespace", kind)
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

// targetRules are exactly what the operator may do in a service namespace.
var targetRules = []any{
	map[string]any{"apiGroups": []any{"apps"}, "resources": []any{"deployments"}, "verbs": []any{"get"}},
	map[string]any{"apiGroups": []any{""}, "resources": []any{"events"}, "verbs": []any{"list"}},
}

func container(t *testing.T, objs []*unstructured.Unstructured) map[string]any {
	t.Helper()
	dep := ofKind(objs, "Deployment")
	if dep == nil {
		t.Fatal("chart renders no Deployment")
	}
	cs, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
	if len(cs) != 1 {
		t.Fatalf("%d containers, want 1", len(cs))
	}
	return cs[0].(map[string]any)
}

func TestDefaultsHaveNoKnowledgeAndNoTargetRole(t *testing.T) {
	requireHelm(t)
	objs := renderWith(t, "any")

	if got := ofKindNamed(objs, "ConfigMap", knowledgeName); len(got) != 0 {
		t.Errorf("default values render a knowledge ConfigMap")
	}
	c := container(t, objs)
	for _, a := range c["args"].([]any) {
		if strings.Contains(a.(string), "--knowledge") {
			t.Errorf("default values pass %s", a)
		}
	}
	for _, e := range c["env"].([]any) {
		if e.(map[string]any)["name"] == "OLORIN_KNOWLEDGE" {
			t.Error("default values set OLORIN_KNOWLEDGE")
		}
	}
	if mounts, _ := c["volumeMounts"].([]any); len(mounts) != 2 {
		t.Errorf("default container has %d mounts, want config and tokens only", len(mounts))
	}
	dep := ofKind(objs, "Deployment")
	if _, found, _ := unstructured.NestedString(dep.Object, "spec", "template", "metadata", "annotations", "checksum/knowledge"); found {
		t.Error("default values set a checksum/knowledge annotation")
	}

	// Without knowledge nothing is investigated, so nothing is read in the
	// service namespaces, and those namespaces need not exist.
	for _, kind := range []string{"Role", "RoleBinding"} {
		if got := ofKindNamed(objs, kind, targetName); len(got) != 0 {
			t.Errorf("default values render a target %s in %s", kind, got[0].GetNamespace())
		}
	}
}

// TestKnowledgeRendersOneTargetRole: with knowledge, the default service's
// namespace gets the target Role and RoleBinding.
func TestKnowledgeRendersOneTargetRole(t *testing.T) {
	requireHelm(t)
	objs := renderWith(t, "any", knowledgeArgs(testKnowledge)...)

	roles := ofKindNamed(objs, "Role", targetName)
	if len(roles) != 1 || roles[0].GetNamespace() != "example" {
		t.Fatalf("target Roles = %v, want one in namespace example", roles)
	}
	rules, _, _ := unstructured.NestedSlice(roles[0].Object, "rules")
	if !reflect.DeepEqual(rules, targetRules) {
		t.Errorf("target Role rules = %v, want exactly %v", rules, targetRules)
	}
	bindings := ofKindNamed(objs, "RoleBinding", targetName)
	if len(bindings) != 1 || bindings[0].GetNamespace() != "example" {
		t.Fatalf("target RoleBindings = %v, want one in namespace example", bindings)
	}
	b := bindings[0].Object
	if ref, _, _ := unstructured.NestedMap(b, "roleRef"); ref["kind"] != "Role" || ref["name"] != targetName {
		t.Errorf("roleRef = %v, want Role %s", ref, targetName)
	}
	subjects, _, _ := unstructured.NestedSlice(b, "subjects")
	want := []any{map[string]any{"kind": "ServiceAccount", "name": release, "namespace": "any"}}
	if !reflect.DeepEqual(subjects, want) {
		t.Errorf("subjects = %v, want the operator ServiceAccount in the release namespace %v", subjects, want)
	}
}

func TestKnowledgeIsMountedVerbatim(t *testing.T) {
	requireHelm(t)
	objs := renderWith(t, "any", knowledgeArgs(testKnowledge)...)

	cm := ofKindNamed(objs, "ConfigMap", knowledgeName)
	if len(cm) != 1 || cm[0].GetNamespace() != "any" {
		t.Fatalf("knowledge ConfigMaps = %v, want one in the release namespace", cm)
	}
	data, _, _ := unstructured.NestedStringMap(cm[0].Object, "data")
	if len(data) != 2 {
		t.Fatalf("knowledge ConfigMap has %d keys, want queries and one playbook: %v", len(data), data)
	}
	// Revisions are hashes of file bytes: every file must arrive unchanged,
	// including its last newline.
	sources := map[string]string{
		"queries.yaml":              "queries.yaml",
		"playbooks/" + playbookFile: "playbooks/" + playbookFile,
	}
	vol := ""
	dep := ofKind(objs, "Deployment")
	vols, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "volumes")
	items := map[string]string{} // path -> key
	for _, v := range vols {
		m := v.(map[string]any)
		cmv, ok := m["configMap"].(map[string]any)
		if !ok || cmv["name"] != knowledgeName {
			continue
		}
		vol = m["name"].(string)
		for _, it := range cmv["items"].([]any) {
			im := it.(map[string]any)
			items[im["path"].(string)] = im["key"].(string)
		}
	}
	if vol == "" {
		t.Fatal("no volume from the knowledge ConfigMap")
	}
	for path, file := range sources {
		want, err := os.ReadFile(filepath.Join(testKnowledge, file))
		if err != nil {
			t.Fatal(err)
		}
		key, ok := items[path]
		if !ok {
			t.Errorf("volume has no file %s; items = %v", path, items)
			continue
		}
		if got := sha([]byte(data[key])); got != sha(want) {
			t.Errorf("%s: sha256 of the mounted file = %s, want %s (the source file's)", path, got, sha(want))
		}
	}
	if len(items) != 2 {
		t.Errorf("volume projects %v, want exactly queries.yaml and the playbook", items)
	}

	c := container(t, objs)
	if !slices.Contains(toStrings(c["args"]), "--knowledge="+knowledgeDir) {
		t.Errorf("args = %v, want --knowledge=%s", c["args"], knowledgeDir)
	}
	var env string
	for _, e := range c["env"].([]any) {
		if m := e.(map[string]any); m["name"] == "OLORIN_KNOWLEDGE" {
			env, _ = m["value"].(string)
		}
	}
	if env != knowledgeDir {
		t.Errorf("OLORIN_KNOWLEDGE = %q, want %s", env, knowledgeDir)
	}
	found := false
	for _, m := range c["volumeMounts"].([]any) {
		if mm := m.(map[string]any); mm["name"] == vol {
			found = true
			if mm["mountPath"] != knowledgeDir || mm["readOnly"] != true {
				t.Errorf("knowledge mount = %v, want read-only at %s", mm, knowledgeDir)
			}
		}
	}
	if !found {
		t.Error("the knowledge volume is not mounted")
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestKnowledgeChecksumFollowsTheFiles(t *testing.T) {
	requireHelm(t)
	checksum := func(dir string) string {
		dep := ofKind(renderWith(t, "any", knowledgeArgs(dir)...), "Deployment")
		sum, found, _ := unstructured.NestedString(dep.Object, "spec", "template", "metadata", "annotations", "checksum/knowledge")
		if !found || sum == "" {
			t.Fatal("pod template has no checksum/knowledge annotation")
		}
		return sum
	}
	// A copy of the knowledge, so that a change can be made to one file.
	copyDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(copyDir, "playbooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"queries.yaml", filepath.Join("playbooks", playbookFile)} {
		b, err := os.ReadFile(filepath.Join(testKnowledge, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copyDir, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := checksum(copyDir)
	if again := checksum(copyDir); again != before {
		t.Fatalf("checksum is not stable: %s then %s", before, again)
	}
	for _, f := range []string{"queries.yaml", filepath.Join("playbooks", playbookFile)} {
		path := filepath.Join(copyDir, f)
		orig, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(orig, []byte("# changed\n")...), 0o600); err != nil {
			t.Fatal(err)
		}
		if after := checksum(copyDir); after == before {
			t.Errorf("checksum did not change when %s changed", f)
		}
		if err := os.WriteFile(path, orig, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlaybooksWithoutQueriesFailRender(t *testing.T) {
	requireHelm(t)
	_, err := render(t, "any", "--set", "tokens.existingSecret="+secretName,
		"--set-file", `knowledge.playbooks.p\.yaml=`+filepath.Join(testKnowledge, "playbooks", playbookFile))
	if err == nil {
		t.Fatal("helm template with playbooks and no queries succeeded, want a failure")
	}
	if !strings.Contains(err.Error(), "knowledge.queries") {
		t.Errorf("error does not name knowledge.queries: %v", err)
	}
}

// TestServicesMustBeObjectsWithoutKnowledge: the old list of names fails the
// render even when no target Role is rendered.
func TestServicesMustBeObjectsWithoutKnowledge(t *testing.T) {
	requireHelm(t)
	_, err := render(t, "any", "--set", "tokens.existingSecret="+secretName, "--set", "config.sources[0].services[0]=example-service")
	if err == nil || !strings.Contains(err.Error(), "config.sources[0].services[0] must be an object") {
		t.Errorf("helm template = %v, want the services error", err)
	}
}

func TestTargetRolesPerDistinctNamespace(t *testing.T) {
	requireHelm(t)
	values := valuesFile(t, []string{"team-a", "team-b", "team-a"}, []string{"team-a"})
	objs := renderWith(t, "any", append([]string{"-f", values}, knowledgeArgs(testKnowledge)...)...)

	spaces := func(kind string) []string {
		var out []string
		for _, o := range ofKindNamed(objs, kind, targetName) {
			out = append(out, o.GetNamespace())
		}
		slices.Sort(out)
		return out
	}
	for _, kind := range []string{"Role", "RoleBinding"} {
		if got := spaces(kind); !slices.Equal(got, []string{"team-a", "team-b"}) {
			t.Errorf("%s namespaces = %v, want team-a and team-b once each", kind, got)
		}
	}
	for _, kind := range []string{"ClusterRole", "ClusterRoleBinding"} {
		if len(ofKindNamed(objs, kind, targetName)) != 0 || ofKind(objs, kind) != nil {
			t.Errorf("chart renders a %s", kind)
		}
	}

	// A service in the release namespace gets its Role there as well, and an
	// all-digit namespace stays a string.
	objs = renderWith(t, "any", append([]string{"-f", valuesFile(t, []string{"any", "team-a", "2024"})}, knowledgeArgs(testKnowledge)...)...)
	for _, kind := range []string{"Role", "RoleBinding"} {
		got := []string{}
		for _, o := range ofKindNamed(objs, kind, targetName) {
			got = append(got, o.GetNamespace())
		}
		slices.Sort(got)
		if !slices.Equal(got, []string{"2024", "any", "team-a"}) {
			t.Errorf("%s namespaces = %v, want 2024, any and team-a", kind, got)
		}
	}
}

func TestTargetRoleIsSufficientAndNoWider(t *testing.T) {
	requireHelm(t)
	env, _, admin := testenv.Start(t)
	ctx := context.Background()
	ns, target, other := testenv.Namespace(t, admin), testenv.Namespace(t, admin), testenv.Namespace(t, admin)

	objs := renderWith(t, ns, append([]string{"-f", valuesFile(t, []string{target})}, knowledgeArgs(testKnowledge)...)...)
	for _, o := range []*unstructured.Unstructured{
		inNamespace(objs, "ServiceAccount", ns),
		inNamespace(objs, "Role", target),
		inNamespace(objs, "RoleBinding", target),
	} {
		if o == nil {
			t.Fatal("chart renders no ServiceAccount, or no Role and RoleBinding in the service namespace")
		}
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("create %s: %v", o.GetKind(), err)
		}
	}
	user, err := env.AddUser(envtest.User{
		Name:   "system:serviceaccount:" + ns + ":" + release,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"},
	}, nil)
	if err != nil {
		t.Fatalf("add user: %v", err)
	}
	uc, err := client.New(user.Config(), client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}

	labels := map[string]string{"app": "w"}
	for _, space := range []string{target, other} {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: space, Name: "demo-worker"},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "w", Image: "example.invalid/w:1"}}},
				},
			},
		}
		if err := admin.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	// Sufficient: what the investigation reads.
	var d appsv1.Deployment
	if err := uc.Get(ctx, client.ObjectKey{Namespace: target, Name: "demo-worker"}, &d); err != nil {
		t.Errorf("get Deployment in the service namespace: %v", err)
	}
	if err := uc.List(ctx, &corev1.EventList{}, client.InNamespace(target)); err != nil {
		t.Errorf("list events in the service namespace: %v", err)
	}

	// No wider.
	forbidden := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s: err = %v, want Forbidden", what, err)
		}
	}
	forbidden("list Deployments in the service namespace", uc.List(ctx, &appsv1.DeploymentList{}, client.InNamespace(target)))
	forbidden("get Secrets in the service namespace", uc.Get(ctx, client.ObjectKey{Namespace: target, Name: "x"}, &corev1.Secret{}))
	forbidden("list Pods in the service namespace", uc.List(ctx, &corev1.PodList{}, client.InNamespace(target)))
	forbidden("update the Deployment", uc.Update(ctx, &d))
	forbidden("get a Deployment in a namespace that is not configured", uc.Get(ctx, client.ObjectKey{Namespace: other, Name: "demo-worker"}, &appsv1.Deployment{}))
	forbidden("list events in a namespace that is not configured", uc.List(ctx, &corev1.EventList{}, client.InNamespace(other)))
}
