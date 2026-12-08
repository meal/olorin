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
	coordinationv1 "k8s.io/api/coordination/v1"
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
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/operator"
	"github.com/meal/olorin/internal/receiver"
	"github.com/meal/olorin/internal/slack"
	"github.com/meal/olorin/internal/slack/fake"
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

// The default image is the published one, at the chart's appVersion: a plain
// `helm install` of a released chart must pull the image of that release.
func TestDefaultImageIsThePublishedOne(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("olorin", "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Version    string `json:"version"`
		AppVersion string `json:"appVersion"`
	}
	if err := yaml.Unmarshal(b, &chart); err != nil {
		t.Fatal(err)
	}
	if chart.AppVersion == "" || chart.AppVersion != chart.Version {
		t.Fatalf("Chart.yaml has version %q and appVersion %q; a release publishes both under one version", chart.Version, chart.AppVersion)
	}
	want := "ghcr.io/meal/olorin:" + chart.AppVersion
	objs := renderWith(t, "olorin-system")
	found := false
	for _, o := range objs {
		if o.GetKind() != "Deployment" {
			continue
		}
		found = true
		if got := onlyContainer(t, o)["image"]; got != want {
			t.Errorf("%s runs image %v, want %s", o.GetName(), got, want)
		}
	}
	if !found {
		t.Fatal("the default render has no Deployment")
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
	if err == nil {
		err = cfg.SlackErr
	}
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

const (
	slackName      = release + "-slack"
	slackSecret    = "olorin-slack"
	slackChannel   = "C0123456789"
	slackTokenFile = "/etc/olorin/slack/token"
)

// slackValues writes values that add a slack block to the operator
// configuration and name the Slack Secret, and returns its path.
func slackValues(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "slack.yaml")
	values := "config:\n  slack:\n    channel: " + slackChannel + "\n    tokenFile: " + slackTokenFile + "\n" +
		"slack:\n  existingSecret: " + slackSecret + "\n"
	if err := os.WriteFile(path, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// renderSlack renders into ns with knowledge, the slack values and
// slack.enabled as given, plus the extra arguments.
func renderSlack(t *testing.T, ns string, enabled bool, extra ...string) string {
	t.Helper()
	args := append([]string{"--set", "tokens.existingSecret=" + secretName, "-f", slackValues(t)}, knowledgeArgs(testKnowledge)...)
	args = append(args, "--set", "slack.enabled="+strconv.FormatBool(enabled))
	out, err := render(t, ns, append(args, extra...)...)
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	return out
}

// documents splits a helm template output into its documents, by text.
func documents(rendered string) []string {
	var docs []string
	for _, d := range strings.Split(rendered, "\n---\n") {
		if d = strings.TrimSpace(strings.TrimPrefix(d, "---")); d != "" {
			docs = append(docs, d)
		}
	}
	return docs
}

// one returns the only object of the kind and name.
func one(t *testing.T, objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	got := ofKindNamed(objs, kind, name)
	if len(got) != 1 {
		t.Fatalf("chart renders %d %s named %s, want one", len(got), kind, name)
	}
	return got[0]
}

func podSpec(t *testing.T, dep *unstructured.Unstructured) map[string]any {
	t.Helper()
	spec, found, err := unstructured.NestedMap(dep.Object, "spec", "template", "spec")
	if !found || err != nil {
		t.Fatalf("Deployment %s has no pod spec: %v", dep.GetName(), err)
	}
	return spec
}

func onlyContainer(t *testing.T, dep *unstructured.Unstructured) map[string]any {
	t.Helper()
	cs, _ := podSpec(t, dep)["containers"].([]any)
	if len(cs) != 1 {
		t.Fatalf("Deployment %s has %d containers, want 1", dep.GetName(), len(cs))
	}
	return cs[0].(map[string]any)
}

// secretVolumes returns the names of the Secrets the Deployment's pod mounts.
func secretVolumes(t *testing.T, dep *unstructured.Unstructured) []string {
	t.Helper()
	var out []string
	for _, v := range podSpec(t, dep)["volumes"].([]any) {
		if s, ok := v.(map[string]any)["secret"].(map[string]any); ok {
			out = append(out, s["secretName"].(string))
		}
	}
	return out
}

// selects reports whether every label of selector is set to the same value
// in labels.
func selects(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// TestNoSlackByDefault: by default nothing of Slack is rendered and the
// render equals the one with slack.enabled=false; enabling Slack changes no
// byte of the operator's own objects.
func TestNoSlackByDefault(t *testing.T) {
	requireHelm(t)
	for _, extra := range [][]string{nil, knowledgeArgs(testKnowledge)} {
		def, err := render(t, "any", append([]string{"--set", "tokens.existingSecret=" + secretName}, extra...)...)
		if err != nil {
			t.Fatalf("helm template: %v", err)
		}
		off, err := render(t, "any", append([]string{"--set", "tokens.existingSecret=" + secretName, "--set", "slack.enabled=false"}, extra...)...)
		if err != nil {
			t.Fatalf("helm template: %v", err)
		}
		if def != off {
			t.Errorf("the default render differs from the render with slack.enabled=false:\n%s\n---\n%s", def, off)
		}
		for _, o := range objects(t, def) {
			if strings.HasSuffix(o.GetName(), "-slack") {
				t.Errorf("the default render has %s %s", o.GetKind(), o.GetName())
			}
		}
	}

	// The same configuration, slack block included, with Slack off and on:
	// every document of the first is in the second unchanged, and the second
	// adds exactly the Slack objects.
	off, on := documents(renderSlack(t, "any", false)), documents(renderSlack(t, "any", true))
	var added []string
	for _, d := range on {
		if !slices.Contains(off, d) {
			added = append(added, d)
		}
	}
	if len(on)-len(added) != len(off) {
		t.Errorf("enabling Slack changed an object of the operator: %d of %d documents kept", len(on)-len(added), len(off))
	}
	var names []string
	for _, d := range added {
		o := objects(t, d)[0]
		names = append(names, o.GetKind()+"/"+o.GetName())
	}
	slices.Sort(names)
	want := []string{"Deployment/" + slackName, "Role/" + slackName, "RoleBinding/" + slackName, "ServiceAccount/" + slackName}
	if !slices.Equal(names, want) {
		t.Errorf("enabling Slack adds %v, want %v", names, want)
	}

	// The slack block reaches the operator's configuration as written, and
	// nothing else in it changes.
	plain, _ := loadConfig(t, renderWith(t, "any", knowledgeArgs(testKnowledge)...))
	withSlack, _ := loadConfig(t, objects(t, renderSlack(t, "any", false)))
	wantSlack := config.Slack{Channel: slackChannel, TokenFile: slackTokenFile, APIURL: config.DefaultSlackAPIURL}
	if withSlack.Slack == nil || *withSlack.Slack != wantSlack {
		t.Errorf("Slack = %+v, want %+v", withSlack.Slack, wantSlack)
	}
	withSlack.Slack = nil
	if !reflect.DeepEqual(withSlack, plain) {
		t.Errorf("the slack block changed the rest of the configuration:\n%+v\n%+v", withSlack, plain)
	}
}

func TestSlackRendersItsOwnIdentity(t *testing.T) {
	requireHelm(t)
	objs := objects(t, renderSlack(t, "any", true))
	dep, op := one(t, objs, "Deployment", slackName), one(t, objs, "Deployment", release)
	if dep.GetNamespace() != "any" {
		t.Errorf("Slack Deployment in namespace %q, want the release namespace", dep.GetNamespace())
	}
	if n, _, _ := unstructured.NestedFieldNoCopy(dep.Object, "spec", "replicas"); n != float64(1) {
		t.Errorf("replicas = %v, want 1", n)
	}
	sa := one(t, objs, "ServiceAccount", slackName)
	if sa.GetNamespace() != "any" || podSpec(t, dep)["serviceAccountName"] != slackName {
		t.Errorf("Slack pod runs as %v, want its own ServiceAccount %s", podSpec(t, dep)["serviceAccountName"], slackName)
	}

	c := onlyContainer(t, dep)
	args := toStrings(c["args"])
	wantArgs := []string{"slack", "--config=/etc/olorin/config/config.yaml", "--leader-elect", "--knowledge=" + knowledgeDir}
	if !slices.Equal(args, wantArgs) {
		t.Errorf("args = %v, want %v", args, wantArgs)
	}
	if c["image"] != onlyContainer(t, op)["image"] {
		t.Errorf("image = %v, want the operator's %v", c["image"], onlyContainer(t, op)["image"])
	}
	if !reflect.DeepEqual(c["resources"], onlyContainer(t, op)["resources"]) {
		t.Errorf("resources = %v, want the operator's defaults %v", c["resources"], onlyContainer(t, op)["resources"])
	}
	for _, p := range []struct{ probe, path string }{{"livenessProbe", "/healthz"}, {"readinessProbe", "/readyz"}} {
		if got, _, _ := unstructured.NestedString(c, p.probe, "httpGet", "path"); got != p.path {
			t.Errorf("%s path = %q, want %s", p.probe, got, p.path)
		}
	}
	var ports []string
	for _, p := range c["ports"].([]any) {
		ports = append(ports, p.(map[string]any)["name"].(string))
	}
	if !slices.Equal(ports, []string{"metrics", "health"}) {
		t.Errorf("ports = %v, want metrics and health only", ports)
	}

	// Mounted: the configuration, the knowledge and only the Slack Secret's
	// token, at the path the configuration names.
	mounts := map[string]string{} // volume -> mountPath
	for _, m := range c["volumeMounts"].([]any) {
		m := m.(map[string]any)
		if m["readOnly"] != true {
			t.Errorf("mount %v is not read-only", m)
		}
		mounts[m["name"].(string)] = m["mountPath"].(string)
	}
	wantMounts := map[string]string{"config": "/etc/olorin/config", "knowledge": knowledgeDir, "slack": filepath.Dir(slackTokenFile)}
	if !reflect.DeepEqual(mounts, wantMounts) {
		t.Errorf("mounts = %v, want %v", mounts, wantMounts)
	}
	vols := map[string]map[string]any{}
	for _, v := range podSpec(t, dep)["volumes"].([]any) {
		v := v.(map[string]any)
		vols[v["name"].(string)] = v
	}
	if name, _, _ := unstructured.NestedString(vols["config"], "configMap", "name"); name != release {
		t.Errorf("config volume from %q, want ConfigMap %s", name, release)
	}
	if name, _, _ := unstructured.NestedString(vols["knowledge"], "configMap", "name"); name != knowledgeName {
		t.Errorf("knowledge volume from %q, want ConfigMap %s", name, knowledgeName)
	}
	wantSecret := map[string]any{"secretName": slackSecret, "items": []any{map[string]any{"key": "token", "path": filepath.Base(slackTokenFile)}}}
	if s, _, _ := unstructured.NestedMap(vols["slack"], "secret"); !reflect.DeepEqual(s, wantSecret) {
		t.Errorf("slack volume = %v, want %v", s, wantSecret)
	}
	if got := secretVolumes(t, dep); !slices.Equal(got, []string{slackSecret}) {
		t.Errorf("the Slack pod mounts Secrets %v, want only %s", got, slackSecret)
	}
	if got := secretVolumes(t, op); !slices.Equal(got, []string{secretName}) {
		t.Errorf("the operator pod mounts Secrets %v, want only %s", got, secretName)
	}

	// It restarts when the configuration or the knowledge changes, as the
	// operator does.
	for _, k := range []string{"checksum/config", "checksum/knowledge"} {
		got, _, _ := unstructured.NestedString(dep.Object, "spec", "template", "metadata", "annotations", k)
		want, _, _ := unstructured.NestedString(op.Object, "spec", "template", "metadata", "annotations", k)
		if got == "" || got != want {
			t.Errorf("%s = %q, want the operator's %q", k, got, want)
		}
	}

	// Neither Deployment adopts the other's pods, and the webhook Service
	// sends nothing to the Slack pod.
	labels := func(dep *unstructured.Unstructured) map[string]string {
		l, _, _ := unstructured.NestedStringMap(dep.Object, "spec", "template", "metadata", "labels")
		return l
	}
	selector := func(dep *unstructured.Unstructured) map[string]string {
		s, _, _ := unstructured.NestedStringMap(dep.Object, "spec", "selector", "matchLabels")
		return s
	}
	svc, _, _ := unstructured.NestedStringMap(one(t, objs, "Service", release).Object, "spec", "selector")
	switch {
	case !selects(selector(dep), labels(dep)):
		t.Errorf("Slack selector %v does not select its pods %v", selector(dep), labels(dep))
	case selects(selector(op), labels(dep)):
		t.Errorf("the operator's selector %v selects the Slack pods %v", selector(op), labels(dep))
	case selects(selector(dep), labels(op)):
		t.Errorf("the Slack selector %v selects the operator's pods %v", selector(dep), labels(op))
	case selects(svc, labels(dep)):
		t.Errorf("the Service selector %v selects the Slack pods %v", svc, labels(dep))
	}
}

// slackRules are exactly what the Slack process may do, all in the release
// namespace. Kubernetes cannot restrict create by name, so the Lease is
// created by a rule of its own.
var slackRules = []any{
	map[string]any{"apiGroups": []any{"olorin.io"}, "resources": []any{"incidents"}, "verbs": []any{"get", "list", "watch"}},
	map[string]any{"apiGroups": []any{"olorin.io"}, "resources": []any{"incidents/status"}, "verbs": []any{"patch"}},
	map[string]any{"apiGroups": []any{""}, "resources": []any{"events"}, "verbs": []any{"create", "patch"}},
	map[string]any{"apiGroups": []any{"coordination.k8s.io"}, "resources": []any{"leases"}, "verbs": []any{"create"}},
	map[string]any{"apiGroups": []any{"coordination.k8s.io"}, "resources": []any{"leases"}, "resourceNames": []any{"olorin-slack"}, "verbs": []any{"get", "update"}},
}

func TestSlackRoleIsExact(t *testing.T) {
	requireHelm(t)
	objs := objects(t, renderSlack(t, "any", true, "-f", valuesFile(t, []string{"team-a"})))
	role := one(t, objs, "Role", slackName)
	if role.GetNamespace() != "any" {
		t.Errorf("Slack Role in namespace %q, want the release namespace", role.GetNamespace())
	}
	if rules, _, _ := unstructured.NestedSlice(role.Object, "rules"); !reflect.DeepEqual(rules, slackRules) {
		t.Errorf("Slack Role rules = %v, want exactly %v", rules, slackRules)
	}
	b := one(t, objs, "RoleBinding", slackName)
	if ref, _, _ := unstructured.NestedMap(b.Object, "roleRef"); b.GetNamespace() != "any" || ref["kind"] != "Role" || ref["name"] != slackName {
		t.Errorf("Slack RoleBinding in %q binds %v, want Role %s in the release namespace", b.GetNamespace(), ref, slackName)
	}
	subjects, _, _ := unstructured.NestedSlice(b.Object, "subjects")
	want := []any{map[string]any{"kind": "ServiceAccount", "name": slackName, "namespace": "any"}}
	if !reflect.DeepEqual(subjects, want) {
		t.Errorf("subjects = %v, want %v", subjects, want)
	}

	// No other binding names the Slack ServiceAccount: it has no rule in a
	// service namespace, nor anywhere else.
	if len(ofKindNamed(objs, "RoleBinding", targetName)) == 0 {
		t.Fatal("test setup: no target RoleBinding rendered")
	}
	for _, o := range objs {
		if o.GetKind() != "RoleBinding" || o.GetName() == slackName {
			continue
		}
		subjects, _, _ := unstructured.NestedSlice(o.Object, "subjects")
		for _, s := range subjects {
			if s.(map[string]any)["name"] == slackName {
				t.Errorf("RoleBinding %s in %s binds the Slack ServiceAccount", o.GetName(), o.GetNamespace())
			}
		}
	}
}

func TestSlackMisconfigurationFailsRender(t *testing.T) {
	requireHelm(t)
	base := []string{"--set", "tokens.existingSecret=" + secretName, "--set", "slack.enabled=true"}
	noSlackBlock := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(noSlackBlock, []byte("slack:\n  existingSecret: "+slackSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no config.slack", append([]string{"-f", noSlackBlock}, knowledgeArgs(testKnowledge)...), "config.slack"},
		{"no slack.existingSecret", append([]string{"-f", slackValues(t), "--set", "slack.existingSecret="}, knowledgeArgs(testKnowledge)...), "slack.existingSecret"},
		{"no knowledge", []string{"-f", slackValues(t)}, "knowledge.queries"},
		// The chart mounts the token at /etc/olorin/slack/token only; any
		// other file there would not exist in the pod.
		{"another token file", append([]string{"-f", slackValues(t), "--set", "config.slack.tokenFile=/etc/olorin/slack/other"}, knowledgeArgs(testKnowledge)...), "config.slack.tokenFile"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := render(t, "any", append(base, tt.args...)...)
			if err == nil {
				t.Fatal("helm template succeeded, want a failure")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error does not name %s: %v", tt.want, err)
			}
		})
	}
}

func TestSlackSecurityContext(t *testing.T) {
	requireHelm(t)
	dep := one(t, objects(t, renderSlack(t, "any", true)), "Deployment", slackName)
	pod, _, _ := unstructured.NestedMap(dep.Object, "spec", "template", "spec", "securityContext")
	if pod["runAsNonRoot"] != true {
		t.Errorf("pod runAsNonRoot = %v, want true", pod["runAsNonRoot"])
	}
	for _, k := range []string{"runAsUser", "runAsGroup"} {
		if id, ok := pod[k].(float64); !ok || id == 0 {
			t.Errorf("pod %s = %v, want a non-zero number", k, pod[k])
		}
	}
	if sp, _, _ := unstructured.NestedString(pod, "seccompProfile", "type"); sp != "RuntimeDefault" {
		t.Errorf("seccompProfile = %q, want RuntimeDefault", sp)
	}
	sc, _, _ := unstructured.NestedMap(onlyContainer(t, dep), "securityContext")
	if sc["readOnlyRootFilesystem"] != true {
		t.Errorf("readOnlyRootFilesystem = %v, want true", sc["readOnlyRootFilesystem"])
	}
	if sc["allowPrivilegeEscalation"] != false {
		t.Errorf("allowPrivilegeEscalation = %v, want false", sc["allowPrivilegeEscalation"])
	}
	if sc["runAsNonRoot"] != true {
		t.Errorf("container runAsNonRoot = %v, want true", sc["runAsNonRoot"])
	}
	if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
		t.Errorf("capabilities.drop = %v, want [ALL]", drop)
	}
}

// TestSlackRoleIsSufficient runs the Slack process as its ServiceAccount,
// leader-elected, against a fake Slack: it elects itself, records the
// election, delivers an investigated incident and stores the delivery. The
// same identity cannot read a Deployment, a Secret or a ConfigMap, nor
// change an Incident.
func TestSlackRoleIsSufficient(t *testing.T) {
	requireHelm(t)
	env, _, admin := testenv.Start(t)
	ctx := context.Background()
	ns, other := testenv.Namespace(t, admin), testenv.Namespace(t, admin)
	objs := objects(t, renderSlack(t, ns, true))
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding"} {
		if err := admin.Create(ctx, one(t, objs, kind, slackName)); err != nil {
			t.Fatalf("create %s: %v", kind, err)
		}
	}
	user, err := env.AddUser(envtest.User{
		Name:   "system:serviceaccount:" + ns + ":" + slackName,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"},
	}, nil)
	if err != nil {
		t.Fatalf("add user: %v", err)
	}

	f := fake.New(token, slackChannel)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	know, err := investigate.LoadKnowledge(testKnowledge)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := slack.NewManager(user.Config(), slack.Options{
		Namespace: ns, Knowledge: know, MetricsAddr: "0", LeaderElect: true,
		Config:     &config.Config{Slack: &config.Slack{Channel: slackChannel, TokenFile: tokenFile, APIURL: srv.URL}},
		Registerer: prometheus.NewRegistry(), SkipNameValidation: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})

	inc := investigatedIncident(t, admin, ns)
	eventually(t, "delivery", func() string {
		var got v1alpha1.Incident
		if err := admin.Get(ctx, client.ObjectKeyFromObject(inc), &got); err != nil {
			return err.Error()
		}
		if d := got.Status.Delivery; d == nil || d.State != v1alpha1.DeliveryDelivered {
			return fmt.Sprintf("delivery = %+v", got.Status.Delivery)
		}
		return ""
	})
	if n := len(f.Messages()); n != 1 {
		t.Errorf("the fake holds %d messages, want 1", n)
	}
	eventually(t, "leader-election event", func() string {
		var events corev1.EventList
		if err := admin.List(ctx, &events, client.InNamespace(ns)); err != nil {
			return err.Error()
		}
		for _, e := range events.Items {
			if e.InvolvedObject.Kind == "Lease" && e.InvolvedObject.Name == "olorin-slack" && e.Reason == "LeaderElection" {
				return ""
			}
		}
		return "no LeaderElection event on Lease olorin-slack"
	})
	// The leader keeps its Lease: a renewal is an update.
	lease := func() *coordinationv1.Lease {
		var l coordinationv1.Lease
		if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "olorin-slack"}, &l); err != nil {
			t.Fatalf("get Lease olorin-slack: %v", err)
		}
		return &l
	}
	first := lease().ResourceVersion
	eventually(t, "Lease renewal", func() string {
		if lease().ResourceVersion == first {
			return "Lease olorin-slack not renewed"
		}
		return ""
	})

	uc, err := client.New(user.Config(), client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	forbidden := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s: err = %v, want Forbidden", what, err)
		}
	}
	key := func(name string) client.ObjectKey { return client.ObjectKey{Namespace: ns, Name: name} }
	forbidden("get a Deployment", uc.Get(ctx, key(release), &appsv1.Deployment{}))
	forbidden("get a Secret", uc.Get(ctx, key(slackSecret), &corev1.Secret{}))
	forbidden("get a ConfigMap", uc.Get(ctx, key(release), &corev1.ConfigMap{}))
	forbidden("list Incidents in another namespace", uc.List(ctx, &v1alpha1.IncidentList{}, client.InNamespace(other)))
	var stored v1alpha1.Incident
	if err := uc.Get(ctx, client.ObjectKeyFromObject(inc), &stored); err != nil {
		t.Fatalf("get the Incident: %v", err)
	}
	forbidden("update an Incident", uc.Update(ctx, stored.DeepCopy()))
	forbidden("update an Incident's status", uc.Status().Update(ctx, stored.DeepCopy()))
	forbidden("delete an Incident", uc.Delete(ctx, stored.DeepCopy()))
	forbidden("get the operator's Lease", uc.Get(ctx, key("olorin-controller"), &coordinationv1.Lease{}))
}

// investigatedIncident stores scenario B of the investigation tests, firing,
// its investigation completed a minute ago.
func investigatedIncident(t *testing.T, c client.Client, ns string) *v1alpha1.Incident {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "internal", "investigate", "testdata", "incidents", "advised-b.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var inc v1alpha1.Incident
	if err := yaml.UnmarshalStrict(raw, &inc); err != nil {
		t.Fatal(err)
	}
	inc.Namespace = ns
	// Only the times the delivery reads are moved; which message is posted
	// is not under test here.
	inv := inc.Status.Investigation
	d := time.Now().Add(-time.Minute).Sub(inv.CompletedAt.Time)
	inv.StartedAt, inv.CompletedAt = metav1.NewTime(inv.StartedAt.Add(d)), metav1.NewTime(inv.CompletedAt.Add(d))
	inv.Advice = nil
	received := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	inc.Spec.FirstReceivedAt, inc.Spec.LastReceivedAt = received, received
	status := inc.Status
	status.Phase = v1alpha1.PhaseFiring
	if err := c.Create(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	inc.Status = status
	if err := c.Status().Update(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	return &inc
}
