// Package charts tests the Helm chart in charts/olorin.
package charts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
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

const (
	metricsName      = release + "-metrics"
	slackMetricsName = slackName + "-metrics"
	dashboardName    = release + "-dashboard"
	dashboardFile    = "olorin.json"
	caConfigMap      = "olorin-ca"
	caDir            = "/etc/olorin/ca"
	caFile           = caDir + "/ca.crt"
	monitoringGroup  = "monitoring.coreos.com/v1"
)

// The objects a render holds, as Kind/name: the operator's own, those that
// come with knowledge and those of the Slack process.
var (
	operatorObjects = []string{
		"ConfigMap/" + release, "Deployment/" + release, "Role/" + release,
		"RoleBinding/" + release, "Service/" + release, "ServiceAccount/" + release,
	}
	knowledgeObjects = []string{"ConfigMap/" + knowledgeName, "Role/" + targetName, "RoleBinding/" + targetName}
	slackObjects     = []string{"Deployment/" + slackName, "Role/" + slackName, "RoleBinding/" + slackName, "ServiceAccount/" + slackName}
)

// triageRules are what the target Role gains with config.triage.enabled,
// and logRules what it gains when config.triage.logs.enabled is on as well.
var (
	triageRules = []any{
		map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"list"}},
		map[string]any{"apiGroups": []any{"apps"}, "resources": []any{"replicasets"}, "verbs": []any{"list"}},
		map[string]any{"apiGroups": []any{"autoscaling"}, "resources": []any{"horizontalpodautoscalers"}, "verbs": []any{"list"}},
	}
	logRules = []any{
		map[string]any{"apiGroups": []any{""}, "resources": []any{"pods/log"}, "verbs": []any{"get"}},
	}
)

// targetRoleBeforeTriage is the document of the target Role as the chart
// rendered it before it knew triage, for the service of the default values.
// %[1]s is the chart's version and %[2]s its appVersion.
const targetRoleBeforeTriage = `# Source: olorin/templates/target-roles.yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: olorin-target
  namespace: "example"
  labels:
    app.kubernetes.io/name: olorin
    app.kubernetes.io/instance: olorin
    app.kubernetes.io/version: "%[2]s"
    app.kubernetes.io/managed-by: Helm
    helm.sh/chart: olorin-%[1]s
rules:
  - apiGroups: [apps]
    resources: [deployments]
    verbs: [get]
  - apiGroups: [""]
    resources: [events]
    verbs: [list]`

// valuesText writes text as a values file and returns its path.
func valuesText(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// renderText renders into ns with the tokens Secret and the extra arguments
// and returns the text.
func renderText(t *testing.T, ns string, extra ...string) string {
	t.Helper()
	out, err := render(t, ns, append([]string{"--set", "tokens.existingSecret=" + secretName}, extra...)...)
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	return out
}

// renderFails renders into ns with the tokens Secret and the extra
// arguments, expects a failure and returns its text.
func renderFails(t *testing.T, ns string, extra ...string) string {
	t.Helper()
	_, err := render(t, ns, append([]string{"--set", "tokens.existingSecret=" + secretName}, extra...)...)
	if err == nil {
		t.Fatal("helm template succeeded, want a failure")
	}
	return err.Error()
}

// kindNames lists objects as Kind/name, sorted.
func kindNames(objs []*unstructured.Unstructured) []string {
	var out []string
	for _, o := range objs {
		out = append(out, o.GetKind()+"/"+o.GetName())
	}
	slices.Sort(out)
	return out
}

// sorted returns the lists joined into one, sorted.
func sorted(lists ...[]string) []string {
	out := slices.Concat(lists...)
	slices.Sort(out)
	return out
}

// docDiff compares two renders document by document. It returns, as
// Kind/name and sorted, the objects whose document is only in after and
// those whose document is only in before; an object that changed is in both.
func docDiff(t *testing.T, before, after string) (added, removed []string) {
	t.Helper()
	b, a := documents(before), documents(after)
	only := func(docs, other []string) []string {
		var objs []*unstructured.Unstructured
		for _, d := range docs {
			if !slices.Contains(other, d) {
				objs = append(objs, objects(t, d)[0])
			}
		}
		return kindNames(objs)
	}
	return only(a, b), only(b, a)
}

// chartVersions reads the chart's version and its appVersion.
func chartVersions(t *testing.T) (version, appVersion string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("olorin", "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Version    string `json:"version"`
		AppVersion string `json:"appVersion"`
	}
	if err := yaml.Unmarshal(b, &chart); err != nil || chart.Version == "" || chart.AppVersion == "" {
		t.Fatalf("Chart.yaml has no version or no appVersion: %v", err)
	}
	return chart.Version, chart.AppVersion
}

// volumeNames lists the volumes of the Deployment's pod.
func volumeNames(t *testing.T, dep *unstructured.Unstructured) []string {
	t.Helper()
	var out []string
	for _, v := range podSpec(t, dep)["volumes"].([]any) {
		out = append(out, v.(map[string]any)["name"].(string))
	}
	return out
}

// everythingOff sets every value this stage added to what it is by default.
var everythingOff = []string{
	"--set", "caBundle.existingConfigMap=", "--set", "caBundle.key=ca.crt",
	"--set", "metrics.serviceMonitor.enabled=false", "--set", "metrics.prometheusRule.enabled=false",
	"--set", "metrics.dashboard.enabled=false",
}

// TestNothingNewByDefault: an installation that sets none of the values of
// this stage gets the objects it got before and no other, the operator pod
// mounts what it mounted, and the render equals the one with every new
// switch explicitly off.
func TestNothingNewByDefault(t *testing.T) {
	requireHelm(t)
	withKnowledge := knowledgeArgs(testKnowledge)
	withSlack := append([]string{"-f", slackValues(t), "--set", "slack.enabled=true"}, withKnowledge...)
	tests := []struct {
		name    string
		args    []string
		want    []string
		volumes []string
	}{
		{"defaults", nil, operatorObjects, []string{"config", "tokens"}},
		{"knowledge", withKnowledge, sorted(operatorObjects, knowledgeObjects), []string{"config", "tokens", "knowledge"}},
		{"knowledge and Slack", withSlack, sorted(operatorObjects, knowledgeObjects, slackObjects), []string{"config", "tokens", "knowledge"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def := renderText(t, "any", tt.args...)
			if off := renderText(t, "any", append(slices.Clone(tt.args), everythingOff...)...); off != def {
				t.Errorf("the default render differs from the render with every new switch off:\n%s\n---\n%s", def, off)
			}
			objs := objects(t, def)
			if got := kindNames(objs); !slices.Equal(got, tt.want) {
				t.Errorf("objects = %v, want %v", got, tt.want)
			}
			for _, o := range objs {
				if v := o.GetAPIVersion(); v == monitoringGroup {
					t.Errorf("the default render has %s %s of %s", o.GetKind(), o.GetName(), v)
				}
			}
			if got := volumeNames(t, one(t, objs, "Deployment", release)); !slices.Equal(got, tt.volumes) {
				t.Errorf("the operator pod has volumes %v, want %v", got, tt.volumes)
			}
		})
	}
}

// targetRoleDocument returns the text of the target Role's document in a
// render.
func targetRoleDocument(t *testing.T, rendered string) string {
	t.Helper()
	var found []string
	for _, d := range documents(rendered) {
		if o := objects(t, d)[0]; o.GetKind() == "Role" && o.GetName() == targetName {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("render has %d target Roles, want one", len(found))
	}
	return found[0]
}

// TestTargetRoleUnchangedWithoutTriage: without triage the target Role is,
// byte for byte, the one the chart rendered before, whether the triage block
// is absent or says no.
func TestTargetRoleUnchangedWithoutTriage(t *testing.T) {
	requireHelm(t)
	version, appVersion := chartVersions(t)
	want := fmt.Sprintf(targetRoleBeforeTriage, version, appVersion)
	for _, triage := range []string{"", "{}", "{enabled: false}", "{enabled: false, logs: {enabled: false, tailLines: 100}}"} {
		args := knowledgeArgs(testKnowledge)
		if triage != "" {
			args = append(args, "-f", valuesText(t, "config:\n  triage: "+triage+"\n"))
		}
		if got := targetRoleDocument(t, renderText(t, "any", args...)); got != want {
			t.Errorf("triage %q: the target Role is\n%s\nwant\n%s", triage, got, want)
		}
	}
}

// TestTriageAddsExactRulesToTheTargetRole: each switch adds its own rules to
// every target Role and nothing else, and the operator's own loader reads the
// same switches from the rendered configuration: the chart grants a read
// exactly when the operator will make it.
func TestTriageAddsExactRulesToTheTargetRole(t *testing.T) {
	requireHelm(t)
	tests := []struct {
		name         string
		triageBlock  string // the config.triage block; "" for none
		triage, logs bool
	}{
		{"no block", "", false, false},
		{"empty block", "{}", false, false},
		{"null block", "null", false, false},
		{"disabled", "{enabled: false}", false, false},
		{"null switches", "{enabled: null, logs: {enabled: null}}", false, false},
		{"disabled with a logs block", "{enabled: false, logs: {enabled: false, tailLines: 50}}", false, false},
		{"enabled", "{enabled: true}", true, false},
		{"enabled with null logs", "{enabled: true, logs: null}", true, false},
		{"enabled with logs disabled", "{enabled: true, logs: {enabled: false, tailLines: 50}}", true, false},
		{"enabled with logs", "{enabled: true, logs: {enabled: true}}", true, true},
		{"enabled with logs and a tail", "{enabled: true, logs: {enabled: true, tailLines: 50}}", true, true},
	}
	for _, tt := range tests {
		// No comma in a name: it becomes part of the values file's path, and
		// helm splits -f at commas.
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"-f", valuesFile(t, []string{"team-a", "team-b"})}, knowledgeArgs(testKnowledge)...)
			if tt.triageBlock != "" {
				args = append(args, "-f", valuesText(t, "config:\n  triage: "+tt.triageBlock+"\n"))
			}
			objs := renderWith(t, "any", args...)

			want := slices.Clone(targetRules)
			if tt.triage {
				want = append(want, triageRules...)
			}
			if tt.logs {
				want = append(want, logRules...)
			}
			roles := ofKindNamed(objs, "Role", targetName)
			if len(roles) != 2 {
				t.Fatalf("%d target Roles, want one per service namespace", len(roles))
			}
			for _, role := range roles {
				if rules, _, _ := unstructured.NestedSlice(role.Object, "rules"); !reflect.DeepEqual(rules, want) {
					t.Errorf("target Role in %s has rules %v, want exactly %v", role.GetNamespace(), rules, want)
				}
			}
			// The operator's own Role, in the release namespace, gains nothing.
			own, _, _ := unstructured.NestedSlice(one(t, objs, "Role", release).Object, "rules")
			plain, _, _ := unstructured.NestedSlice(one(t, renderWith(t, "any"), "Role", release).Object, "rules")
			if !reflect.DeepEqual(own, plain) {
				t.Errorf("the operator's Role in the release namespace changed: %v, want %v", own, plain)
			}

			cfg, text := loadConfig(t, objs)
			if got := cfg.Triage != nil; got != tt.triage {
				t.Errorf("the operator reads triage = %v from the rendered configuration, the chart %v:\n%s", got, tt.triage, text)
			}
			if got := cfg.Triage != nil && cfg.Triage.Logs != nil; got != tt.logs {
				t.Errorf("the operator reads triage logs = %v from the rendered configuration, the chart %v:\n%s", got, tt.logs, text)
			}
		})
	}
}

// TestTriageChangesOnlyWhatItMust: switching triage on changes the
// configuration, the pod that reads it and the target Role. The bindings,
// the operator's own Role and everything else stay byte for byte.
func TestTriageChangesOnlyWhatItMust(t *testing.T) {
	requireHelm(t)
	off := renderText(t, "any", knowledgeArgs(testKnowledge)...)
	for _, triage := range []string{"{enabled: true}", "{enabled: true, logs: {enabled: true}}"} {
		on := renderText(t, "any", append([]string{"-f", valuesText(t, "config:\n  triage: "+triage+"\n")}, knowledgeArgs(testKnowledge)...)...)
		added, removed := docDiff(t, off, on)
		want := []string{"ConfigMap/" + release, "Deployment/" + release, "Role/" + targetName}
		if !slices.Equal(added, want) || !slices.Equal(removed, want) {
			t.Errorf("triage %s changed %v into %v, want only %v to change", triage, removed, added, want)
		}
	}
}

// TestTriageWithoutKnowledgeRendersNoRole: only an operator with knowledge
// investigates, so triage alone reads nothing and no Role is rendered for it.
func TestTriageWithoutKnowledgeRendersNoRole(t *testing.T) {
	requireHelm(t)
	objs := renderWith(t, "any", "-f", valuesText(t, "config:\n  triage: {enabled: true, logs: {enabled: true}}\n"))
	if got := kindNames(objs); !slices.Equal(got, operatorObjects) {
		t.Errorf("objects = %v, want %v and no target Role", got, operatorObjects)
	}
	for _, o := range objs {
		if o.GetNamespace() != "any" {
			t.Errorf("%s %s is in namespace %q, want the release namespace", o.GetKind(), o.GetName(), o.GetNamespace())
		}
	}
	if cfg, _ := loadConfig(t, objs); cfg.Triage == nil || cfg.Triage.Logs == nil {
		t.Errorf("the triage block did not reach the configuration: %+v", cfg.Triage)
	}
}

// TestTriageMisconfigurationFailsRender: a switch that is not true or false
// could mean one thing to the template and another to the operator, and logs
// without triage stop the operator at start-up. Neither installs, with or
// without knowledge.
func TestTriageMisconfigurationFailsRender(t *testing.T) {
	requireHelm(t)
	file := func(triage string) []string {
		return []string{"-f", valuesText(t, "config:\n  triage: "+triage+"\n")}
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"logs without triage", file("{logs: {enabled: true}}"), "config.triage.logs.enabled needs config.triage.enabled"},
		{"logs with triage off", file("{enabled: false, logs: {enabled: true}}"), "config.triage.logs.enabled needs config.triage.enabled"},
		{"a string that says false", []string{"--set-string", "config.triage.enabled=false"}, "config.triage.enabled must be true or false"},
		{"a string that says true", file(`{enabled: "true"}`), "config.triage.enabled must be true or false"},
		{"a number", file("{enabled: 1}"), "config.triage.enabled must be true or false"},
		{"logs switch a string", file(`{enabled: true, logs: {enabled: "true"}}`), "config.triage.logs.enabled must be true or false"},
		{"triage not an object", file("true"), "config.triage must be an object"},
		{"logs not an object", file("{enabled: true, logs: true}"), "config.triage.logs must be an object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, knowledge := range [][]string{nil, knowledgeArgs(testKnowledge)} {
				if err := renderFails(t, "any", append(slices.Clone(tt.args), knowledge...)...); !strings.Contains(err, tt.want) {
					t.Errorf("error does not say %q: %s", tt.want, err)
				}
			}
		})
	}
}

// allowed asks the API server whether the ServiceAccount sa of namespace
// saNamespace may do verb on the resource in namespace ns.
func allowed(t *testing.T, admin client.Client, saNamespace, sa, ns, verb, group, resource, subresource string) bool {
	t.Helper()
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   "system:serviceaccount:" + saNamespace + ":" + sa,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + saNamespace, "system:authenticated"},
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: ns, Verb: verb, Group: group, Resource: resource, Subresource: subresource,
		},
	}}
	if err := admin.Create(context.Background(), review); err != nil {
		t.Fatalf("SubjectAccessReview: %v", err)
	}
	return review.Status.Allowed
}

// TestTriageRoleIsSufficientAndNoWider asks a real API server what the
// operator's ServiceAccount may do in a service namespace with the rendered
// Role: without triage, with triage, and with triage and logs. Each switch
// allows its reads and no other verb, resource or namespace. There is no
// kubelet here, so a log is not read; the API server is asked whether it
// would be.
func TestTriageRoleIsSufficientAndNoWider(t *testing.T) {
	requireHelm(t)
	env, _, admin := testenv.Start(t)
	ctx := context.Background()

	const always, withTriage, withLogs, never = "always", "triage", "logs", "never"
	matrix := []struct {
		needs                              string
		verb, group, resource, subresource string
	}{
		{always, "get", "apps", "deployments", ""},
		{always, "list", "", "events", ""},
		{withTriage, "list", "", "pods", ""},
		{withTriage, "list", "apps", "replicasets", ""},
		{withTriage, "list", "autoscaling", "horizontalpodautoscalers", ""},
		{withLogs, "get", "", "pods", "log"},

		{never, "get", "", "pods", ""},
		{never, "watch", "", "pods", ""},
		{never, "create", "", "pods", ""},
		{never, "delete", "", "pods", ""},
		{never, "list", "", "pods", "log"},
		{never, "create", "", "pods", "exec"},
		{never, "get", "", "pods", "exec"},
		{never, "create", "", "pods", "portforward"},
		{never, "create", "", "pods", "eviction"},
		{never, "get", "", "secrets", ""},
		{never, "list", "", "secrets", ""},
		{never, "get", "", "configmaps", ""},
		{never, "list", "", "configmaps", ""},
		{never, "list", "", "services", ""},
		{never, "watch", "", "events", ""},
		{never, "create", "", "events", ""},
		{never, "list", "apps", "deployments", ""},
		{never, "update", "apps", "deployments", ""},
		{never, "patch", "apps", "deployments", ""},
		{never, "patch", "apps", "deployments", "scale"},
		{never, "get", "apps", "replicasets", ""},
		{never, "watch", "apps", "replicasets", ""},
		{never, "delete", "apps", "replicasets", ""},
		{never, "list", "apps", "statefulsets", ""},
		{never, "get", "autoscaling", "horizontalpodautoscalers", ""},
		{never, "watch", "autoscaling", "horizontalpodautoscalers", ""},
		{never, "patch", "autoscaling", "horizontalpodautoscalers", ""},
		{never, "list", "olorin.io", "incidents", ""},
	}
	variants := []struct {
		name, block  string
		triage, logs bool
	}{
		{"without triage", "", false, false},
		{"triage", "{enabled: true}", true, false},
		{"triage and logs", "{enabled: true, logs: {enabled: true}}", true, true},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			ns, target, other := testenv.Namespace(t, admin), testenv.Namespace(t, admin), testenv.Namespace(t, admin)
			args := append([]string{"-f", valuesFile(t, []string{target})}, knowledgeArgs(testKnowledge)...)
			if v.block != "" {
				args = append(args, "-f", valuesText(t, "config:\n  triage: "+v.block+"\n"))
			}
			objs := renderWith(t, ns, args...)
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

			// The API server's authorizer learns of a new Role and RoleBinding
			// a moment after they are created: wait until the rule every
			// variant has is honoured before judging the others.
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
				if allowed(t, admin, ns, release, target, "get", "apps", "deployments", "") {
					break
				}
			}

			for _, m := range matrix {
				want := m.needs == always || (m.needs == withTriage && v.triage) || (m.needs == withLogs && v.logs)
				what := strings.TrimSuffix(m.verb+" "+strings.TrimPrefix(m.group+"/", "/")+m.resource+"/"+m.subresource, "/")
				if got := allowed(t, admin, ns, release, target, m.verb, m.group, m.resource, m.subresource); got != want {
					t.Errorf("%s in the service namespace: allowed = %v, want %v", what, got, want)
				}
				if allowed(t, admin, ns, release, other, m.verb, m.group, m.resource, m.subresource) {
					t.Errorf("%s is allowed in a namespace that is not configured", what)
				}
			}

			// The same through the ServiceAccount's own client: the lists
			// triage makes succeed with it and are refused without it.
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
			if err := uc.List(ctx, &corev1.EventList{}, client.InNamespace(target)); err != nil {
				t.Fatalf("control: list events in the service namespace: %v", err)
			}
			for _, list := range []client.ObjectList{&corev1.PodList{}, &appsv1.ReplicaSetList{}, &autoscalingv2.HorizontalPodAutoscalerList{}} {
				err := uc.List(ctx, list, client.InNamespace(target))
				if v.triage && err != nil {
					t.Errorf("list %T in the service namespace: %v", list, err)
				}
				if !v.triage && !apierrors.IsForbidden(err) {
					t.Errorf("list %T in the service namespace without triage: err = %v, want Forbidden", list, err)
				}
				if err := uc.List(ctx, list, client.InNamespace(other)); !apierrors.IsForbidden(err) {
					t.Errorf("list %T in a namespace that is not configured: err = %v, want Forbidden", list, err)
				}
			}
			if err := uc.Get(ctx, client.ObjectKey{Namespace: target, Name: "x"}, &corev1.Pod{}); !apierrors.IsForbidden(err) {
				t.Errorf("get a Pod in the service namespace: err = %v, want Forbidden", err)
			}
			if err := uc.List(ctx, &corev1.SecretList{}, client.InNamespace(target)); !apierrors.IsForbidden(err) {
				t.Errorf("list Secrets in the service namespace: err = %v, want Forbidden", err)
			}
		})
	}
}

// named returns the entry called name of a list of volumes or mounts, or nil.
func named(list any, name string) map[string]any {
	entries, _ := list.([]any)
	for _, e := range entries {
		if m, ok := e.(map[string]any); ok && m["name"] == name {
			return m
		}
	}
	return nil
}

// caFileValues writes values whose advisor and Prometheus name file as
// their CA bundle; "" leaves the source out.
func caFileValues(t *testing.T, advisor, prometheus string) string {
	t.Helper()
	text := "config:\n"
	if advisor != "" {
		text += "  advisor:\n    url: https://model.internal/v1\n    model: qwen-27b\n    caFile: " + advisor + "\n"
	}
	if prometheus != "" {
		text += "  evidence:\n    prometheus:\n      url: https://prometheus.internal:9090\n      caFile: " + prometheus + "\n"
	}
	return valuesText(t, text)
}

// TestCABundleIsMountedInTheOperatorOnly: caBundle.existingConfigMap mounts
// one key of that ConfigMap, read-only, as /etc/olorin/ca/ca.crt in the
// operator pod, whatever the key is called, so the caFile of the
// configuration is the same for every bundle. The Slack process contacts
// Slack only and mounts nothing of it.
func TestCABundleIsMountedInTheOperatorOnly(t *testing.T) {
	requireHelm(t)
	plain := append([]string{"-f", slackValues(t), "--set", "slack.enabled=true"}, knowledgeArgs(testKnowledge)...)
	bundle := append(slices.Clone(plain), "--set", "caBundle.existingConfigMap="+caConfigMap)
	tests := []struct {
		name string
		args []string
		key  string
	}{
		{"default key", nil, "ca.crt"},
		{"another key", []string{"--set", "caBundle.key=ca-bundle.pem"}, "ca-bundle.pem"},
		{"empty key", []string{"--set", "caBundle.key="}, "ca.crt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append(slices.Clone(bundle), "-f", caFileValues(t, caFile, caFile))
			objs := renderWith(t, "any", append(args, tt.args...)...)
			op, sl := one(t, objs, "Deployment", release), one(t, objs, "Deployment", slackName)

			wantVolume := map[string]any{"name": "ca", "configMap": map[string]any{
				"name":  caConfigMap,
				"items": []any{map[string]any{"key": tt.key, "path": filepath.Base(caFile)}},
			}}
			if got := named(podSpec(t, op)["volumes"], "ca"); !reflect.DeepEqual(got, wantVolume) {
				t.Errorf("ca volume = %v, want %v", got, wantVolume)
			}
			wantMount := map[string]any{"name": "ca", "mountPath": caDir, "readOnly": true}
			if got := named(onlyContainer(t, op)["volumeMounts"], "ca"); !reflect.DeepEqual(got, wantMount) {
				t.Errorf("ca mount = %v, want %v", got, wantMount)
			}
			if got, want := volumeNames(t, op), []string{"config", "tokens", "knowledge", "ca"}; !slices.Equal(got, want) {
				t.Errorf("the operator pod has volumes %v, want %v", got, want)
			}
			if got, want := volumeNames(t, sl), []string{"config", "knowledge", "slack"}; !slices.Equal(got, want) {
				t.Errorf("the Slack pod has volumes %v, want %v and no CA bundle", got, want)
			}
			if got := len(onlyContainer(t, sl)["volumeMounts"].([]any)); got != 3 {
				t.Errorf("the Slack container has %d mounts, want 3", got)
			}

			// The file the configuration names is the file the volume holds.
			cfg, text := loadConfig(t, objs)
			if cfg.Advisor == nil || cfg.Advisor.CAFile != caFile || cfg.Prometheus == nil || cfg.Prometheus.CAFile != caFile {
				t.Errorf("the configuration does not name %s for both sources:\n%s", caFile, text)
			}
		})
	}

	// Naming the ConfigMap changes the operator's Deployment and nothing else.
	added, removed := docDiff(t, renderText(t, "any", plain...), renderText(t, "any", bundle...))
	if want := []string{"Deployment/" + release}; !slices.Equal(added, want) || !slices.Equal(removed, want) {
		t.Errorf("the CA bundle changed %v into %v, want only %v to change", removed, added, want)
	}
}

// TestCABundleMisconfigurationFailsRender: a caFile under /etc/olorin/ca/
// that the chart does not mount would make every query of that source fail
// at the first incident. It does not install, however the directory is
// spelled, and neither does the directory itself. A bundle that lies elsewhere
// needs no ConfigMap, and a mounted bundle need not be used.
func TestCABundleMisconfigurationFailsRender(t *testing.T) {
	requireHelm(t)
	bundle := []string{"--set", "caBundle.existingConfigMap=" + caConfigMap}
	other := caDir + "/other.pem"
	fails := []struct {
		name string
		args []string
		want []string
	}{
		{"the advisor without the bundle", []string{"-f", caFileValues(t, caFile, "")},
			[]string{"config.advisor.caFile", "caBundle.existingConfigMap"}},
		{"Prometheus without the bundle", []string{"-f", caFileValues(t, "", caFile)},
			[]string{"config.evidence.prometheus.caFile", "caBundle.existingConfigMap"}},
		{"the advisor with another file of the directory", append([]string{"-f", caFileValues(t, other, caFile)}, bundle...),
			[]string{"config.advisor.caFile", caFile}},
		{"Prometheus with another file of the directory", append([]string{"-f", caFileValues(t, caFile, other)}, bundle...),
			[]string{"config.evidence.prometheus.caFile", caFile}},
		// Another spelling of the directory names the same place.
		{"the advisor with a doubled slash, without the bundle", []string{"-f", caFileValues(t, "/"+other, "")},
			[]string{"config.advisor.caFile", "caBundle.existingConfigMap"}},
		{"Prometheus with a dot segment, without the bundle", []string{"-f", caFileValues(t, "", "/etc/./olorin/ca/ca.crt")},
			[]string{"config.evidence.prometheus.caFile", "caBundle.existingConfigMap"}},
		{"the advisor with a parent segment, without the bundle", []string{"-f", caFileValues(t, "/etc/olorin/tokens/../ca/ca.crt", "")},
			[]string{"config.advisor.caFile", "caBundle.existingConfigMap"}},
		{"the advisor with the directory itself, without the bundle", []string{"-f", caFileValues(t, caDir, "")},
			[]string{"config.advisor.caFile", "caBundle.existingConfigMap"}},
		{"Prometheus with the directory and a slash, without the bundle", []string{"-f", caFileValues(t, "", caDir+"/")},
			[]string{"config.evidence.prometheus.caFile", "caBundle.existingConfigMap"}},
		{"the advisor with the directory itself", append([]string{"-f", caFileValues(t, caDir, caFile)}, bundle...),
			[]string{"config.advisor.caFile", caFile}},
		{"Prometheus with another file, spelled with a doubled slash", append([]string{"-f", caFileValues(t, caFile, caDir+"//other.pem")}, bundle...),
			[]string{"config.evidence.prometheus.caFile", caFile}},
		// The operator takes a clean path only, so the mounted file under
		// another spelling is not a file it would read.
		{"the advisor with the mounted file under another spelling", append([]string{"-f", caFileValues(t, "//etc/olorin//ca/./ca.crt", caFile)}, bundle...),
			[]string{"config.advisor.caFile", caFile}},
	}
	for _, tt := range fails {
		t.Run(tt.name, func(t *testing.T) {
			err := renderFails(t, "any", append(tt.args, knowledgeArgs(testKnowledge)...)...)
			for _, want := range tt.want {
				if !strings.Contains(err, want) {
					t.Errorf("error does not name %s: %s", want, err)
				}
			}
		})
	}

	const inTokens, clusterCA = "/etc/olorin/tokens/ca.crt", "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	for _, args := range [][]string{
		{"-f", caFileValues(t, inTokens, clusterCA)},
		append([]string{"-f", caFileValues(t, clusterCA, inTokens)}, bundle...),
		// A path that only starts like the directory is another place.
		{"-f", caFileValues(t, caDir+"-other/ca.crt", "/etc/olorin/ca.crt")},
		bundle,
	} {
		loadConfig(t, renderWith(t, "any", append(args, knowledgeArgs(testKnowledge)...)...))
	}
}

// example returns the commented example of the config block name in
// values.yaml as values: the line "  # <name>:" and the comment lines
// indented under it, without their comment marks.
func example(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("olorin", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case len(out) == 0 && line == "  # "+name+":":
			out = append(out, "  "+name+":")
		case len(out) > 0 && strings.HasPrefix(line, "  #   "):
			out = append(out, "  "+strings.TrimPrefix(line, "  # "))
		case len(out) > 0:
			return "config:\n" + strings.Join(out, "\n") + "\n"
		}
	}
	t.Fatalf("values.yaml has no commented example of config.%s", name)
	return ""
}

// TestValuesExamplesLoad: the commented examples of config.triage and
// config.advisor in values.yaml, uncommented as they stand, render and load
// as an operator configuration with triage, log excerpts, the agent and the
// mounted CA bundle, and the target Role then holds every rule.
func TestValuesExamplesLoad(t *testing.T) {
	requireHelm(t)
	args := append([]string{
		"-f", valuesText(t, example(t, "triage")), "-f", valuesText(t, example(t, "advisor")),
		"--set", "caBundle.existingConfigMap=" + caConfigMap,
	}, knowledgeArgs(testKnowledge)...)
	objs := renderWith(t, "any", args...)
	cfg, text := loadConfig(t, objs)

	if cfg.Triage == nil || cfg.Triage.Logs == nil || cfg.Triage.Logs.TailLines != config.DefaultLogTailLines {
		t.Errorf("the triage example does not switch on triage and logs with the default tail:\n%s", text)
	}
	if cfg.Advisor == nil || cfg.Advisor.Agent == nil {
		t.Fatalf("the advisor example does not switch on the agent:\n%s", text)
	}
	wantAgent := config.Agent{MaxRounds: config.DefaultAgentRounds, MaxReads: config.DefaultAgentReads, Reasoning: "low"}
	if *cfg.Advisor.Agent != wantAgent {
		t.Errorf("Agent = %+v, want the documented defaults %+v", *cfg.Advisor.Agent, wantAgent)
	}
	if cfg.Advisor.CAFile != caFile {
		t.Errorf("advisor.caFile = %q, want %s, the file caBundle mounts", cfg.Advisor.CAFile, caFile)
	}
	want := slices.Concat(targetRules, triageRules, logRules)
	if rules, _, _ := unstructured.NestedSlice(one(t, objs, "Role", targetName).Object, "rules"); !reflect.DeepEqual(rules, want) {
		t.Errorf("target Role rules = %v, want %v", rules, want)
	}
}

// descText reads the name and the label names out of a metric description.
var descText = regexp.MustCompile(`^Desc\{fqName: "([^"]+)", .*variableLabels: \{([^}]*)\}\}$`)

// olorinMetrics returns every metric the operator and the Slack process
// register, with its label names. The names are built from a namespace, a
// subsystem and a name, so they are read from the collectors themselves and
// not from the source text.
func olorinMetrics(t *testing.T) map[string][]string {
	t.Helper()
	reg := prometheus.NewRegistry()
	receiver.NewMetrics(reg)
	investigate.NewMetrics(reg)
	slack.NewMetrics(reg)
	descs := make(chan *prometheus.Desc)
	go func() {
		reg.Describe(descs)
		close(descs)
	}()
	known := map[string][]string{}
	for d := range descs {
		m := descText.FindStringSubmatch(d.String())
		if m == nil {
			t.Errorf("cannot read the name and the labels of %s", d)
			continue
		}
		known[m[1]] = nil
		if m[2] != "" {
			known[m[1]] = strings.Split(m[2], ",")
		}
	}
	for name, labels := range map[string][]string{
		"olorin_receiver_alerts_received_total":       nil,
		"olorin_investigation_duration_seconds":       nil,
		"olorin_investigation_evidence_records_total": {"source", "state"},
		"olorin_slack_failures_total":                 {"class"},
	} {
		if got, ok := known[name]; !ok || !slices.Equal(got, labels) {
			t.Fatalf("metric %s: labels %v (registered: %v), want %v", name, got, ok, labels)
		}
	}
	return known
}

// matcherValues are the values a matcher of an alert or a panel may name
// for a label of a metric, from the constants the code counts with.
var matcherValues = map[string][]string{
	"olorin_investigation_investigations_total outcome": {
		string(v1alpha1.OutcomeComplete), string(v1alpha1.OutcomePartial),
		string(v1alpha1.OutcomeNoProcedure), string(v1alpha1.OutcomeNoTarget),
	},
	"olorin_investigation_evidence_records_total state": {
		string(evidence.StateAvailable), string(evidence.StateMissing), string(evidence.StateError),
	},
	"olorin_investigation_evidence_records_total source": {evidence.SourcePrometheus, evidence.SourceKubernetes},
	"olorin_advice_assessments_total state": {
		string(v1alpha1.AdviceComplete), string(v1alpha1.AdviceRejected),
		string(v1alpha1.AdviceNoEvidence), string(v1alpha1.AdviceFailed),
	},
	"olorin_slack_failures_total class": {
		slack.ClassUnreachable, slack.ClassTimeout, slack.ClassRateLimited,
		slack.ClassAuth, slack.ClassChannel, slack.ClassRejected,
	},
}

var (
	// metricUse is one use of an Olorin metric: the series name as written
	// and the selector after it, if any.
	metricUse = regexp.MustCompile(`\b(olorin_[a-z_]+)(\{[^{}]*\})?`)
	// labelMatcher is one matcher of a selector.
	labelMatcher = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*(=~|!~|!=|=)\s*"([^"]*)"`)
	// grouping is the label list of a by or without clause.
	grouping = regexp.MustCompile(`\b(?:by|without)\s*\(([^()]*)\)`)
)

// isHistogram: Olorin's histograms are its metrics of seconds.
func isHistogram(name string) bool { return strings.HasSuffix(name, "_seconds") }

// exprProblems checks a PromQL expression of an alert or a panel against the
// metrics Olorin registers and returns the metrics it uses and what is wrong
// with it. Every series is one of those metrics (a histogram by its _bucket,
// _sum or _count), every selector limits the namespace with the matcher
// given and names only labels the metric has, with values the code sets, and
// every by clause groups by labels of the metrics used or by namespace, job
// or le. There is no PromQL parser here: it reads names and brackets, not
// grammar.
func exprProblems(expr string, known map[string][]string, namespace string) (used, problems []string) {
	problem := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	for _, pair := range []string{"()", "{}", "[]"} {
		if strings.Count(expr, pair[:1]) != strings.Count(expr, pair[1:]) {
			problem("unbalanced %s in %q", pair, expr)
		}
	}
	groupable := map[string]bool{"namespace": true, "job": true}
	for _, use := range metricUse.FindAllStringSubmatch(expr, -1) {
		written, selector := use[1], use[2]
		name, series := written, ""
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			if base := strings.TrimSuffix(written, suffix); base != written && isHistogram(base) {
				name, series = base, suffix
			}
		}
		labels, ok := known[name]
		if !ok {
			problem("%s is not a metric Olorin registers", written)
			continue
		}
		if isHistogram(name) && series == "" {
			problem("%s is a histogram and has no series of that name; use _bucket, _sum or _count", written)
		}
		used = append(used, name)
		for _, l := range labels {
			groupable[l] = true
		}
		if series == "_bucket" {
			groupable["le"] = true
		}
		inNamespace := false
		for _, m := range labelMatcher.FindAllStringSubmatch(selector, -1) {
			label, op, value := m[1], m[2], m[3]
			if label == "namespace" {
				inNamespace = op+`"`+value+`"` == namespace
				continue
			}
			if !slices.Contains(labels, label) {
				problem("%s has no label %s (it has %v)", written, label, labels)
				continue
			}
			values, listed := matcherValues[name+" "+label]
			if !listed || (op != "=" && op != "=~") {
				problem("%s%s%q: the test knows no values of %s for that matcher", label, op, value, written)
				continue
			}
			for _, v := range strings.Split(value, "|") {
				if !slices.Contains(values, v) {
					problem("%s is never counted with %s=%q; the values are %v", written, label, v, values)
				}
			}
		}
		if !inNamespace {
			problem("%s%s does not select namespace%s", written, selector, namespace)
		}
	}
	if len(used) == 0 {
		problem("%q uses no metric of Olorin", expr)
	}
	for _, g := range grouping.FindAllStringSubmatch(expr, -1) {
		for _, l := range strings.Split(g[1], ",") {
			if l = strings.TrimSpace(l); l != "" && !groupable[l] {
				problem("groups by %s, which no metric of %q has", l, expr)
			}
		}
	}
	return used, problems
}

// checkExpr reports what exprProblems finds in the expression of the alert
// or panel where, and returns the metrics the expression uses.
func checkExpr(t *testing.T, where, expr string, known map[string][]string, namespace string) []string {
	t.Helper()
	used, problems := exprProblems(expr, known, namespace)
	for _, p := range problems {
		t.Errorf("%s: %s", where, p)
	}
	return used
}

// TestExprProblems: the checker of expressions accepts the forms the alerts
// and panels use and finds each kind of mistake it is there for.
func TestExprProblems(t *testing.T) {
	known := olorinMetrics(t)
	const ns = `="any"`
	good := []string{
		`absent(olorin_receiver_alerts_received_total{namespace="any"})`,
		`sum by (namespace, job, source) (increase(olorin_investigation_evidence_records_total{namespace="any", state="error"}[30m])) > 0`,
		`histogram_quantile(0.9, sum by (le, step) (rate(olorin_advice_model_call_duration_seconds_bucket{namespace="any"}[5m])))`,
		`sum by (class) (olorin_slack_failures_total{namespace="any", class=~"auth|channel"})`,
	}
	for _, expr := range good {
		if _, problems := exprProblems(expr, known, ns); len(problems) != 0 {
			t.Errorf("the checker refuses %s: %v", expr, problems)
		}
	}
	bad := map[string]string{
		"an unknown metric":       `increase(olorin_receiver_no_such_series_total{namespace="any"}[5m])`,
		"no metric":               `vector(1)`,
		"no selector":             `increase(olorin_receiver_write_failures_total[5m])`,
		"another namespace":       `increase(olorin_receiver_write_failures_total{namespace="other"}[5m])`,
		"a label it has not":      `increase(olorin_receiver_write_failures_total{namespace="any", reason="x"}[5m])`,
		"a value never set":       `increase(olorin_advice_assessments_total{namespace="any", state="failed"}[5m])`,
		"values the test ignores": `increase(olorin_receiver_alerts_skipped_total{namespace="any", reason="malformed"}[5m])`,
		"a bare histogram":        `olorin_investigation_duration_seconds{namespace="any"}`,
		"a bucket of a counter":   `olorin_slack_posts_total_bucket{namespace="any"}`,
		"grouping by a stranger":  `sum by (outcome) (olorin_slack_posts_total{namespace="any"})`,
		"le without buckets":      `sum by (le) (olorin_investigation_duration_seconds_count{namespace="any"})`,
		"an open bracket":         `sum(increase(olorin_slack_posts_total{namespace="any"}[5m])`,
	}
	for name, expr := range bad {
		if _, problems := exprProblems(expr, known, ns); len(problems) == 0 {
			t.Errorf("%s: the checker accepts %s", name, expr)
		}
	}
}

// withSlackOr returns the arguments of a render with knowledge and, when
// asked, the Slack process.
func withSlackOr(t *testing.T, withSlack bool) []string {
	t.Helper()
	args := knowledgeArgs(testKnowledge)
	if withSlack {
		args = append([]string{"-f", slackValues(t), "--set", "slack.enabled=true"}, args...)
	}
	return args
}

func podLabels(dep *unstructured.Unstructured) map[string]string {
	l, _, _ := unstructured.NestedStringMap(dep.Object, "spec", "template", "metadata", "labels")
	return l
}

// TestServiceMonitorScrapesTheMetricsServices: the ServiceMonitor comes with
// a metrics Service for the operator, and one for the Slack process when
// that runs, and with nothing else. It selects exactly those Services in the
// release namespace, never the webhook Service; each sends to the metrics
// port of its own pods only.
func TestServiceMonitorScrapesTheMetricsServices(t *testing.T) {
	requireHelm(t)
	const ns = "olorin-system"
	for _, withSlack := range []bool{false, true} {
		t.Run(fmt.Sprintf("slack=%v", withSlack), func(t *testing.T) {
			base := withSlackOr(t, withSlack)
			off := renderText(t, ns, base...)
			on := renderText(t, ns, append(slices.Clone(base), "--set", "metrics.serviceMonitor.enabled=true")...)
			objs := objects(t, on)

			pods := map[string]map[string]string{metricsName: podLabels(one(t, objs, "Deployment", release))}
			wantAdded := []string{"Service/" + metricsName, "ServiceMonitor/" + release}
			if withSlack {
				pods[slackMetricsName] = podLabels(one(t, objs, "Deployment", slackName))
				wantAdded = sorted(wantAdded, []string{"Service/" + slackMetricsName})
			}
			if added, removed := docDiff(t, off, on); !slices.Equal(added, wantAdded) || len(removed) != 0 {
				t.Errorf("the ServiceMonitor adds %v and changes %v, want %v added and nothing changed", added, removed, wantAdded)
			}

			sm := one(t, objs, "ServiceMonitor", release)
			if sm.GetAPIVersion() != monitoringGroup || sm.GetNamespace() != ns {
				t.Errorf("ServiceMonitor is %s in %q, want %s in the release namespace", sm.GetAPIVersion(), sm.GetNamespace(), monitoringGroup)
			}
			if spaces, _, _ := unstructured.NestedStringSlice(sm.Object, "spec", "namespaceSelector", "matchNames"); !slices.Equal(spaces, []string{ns}) {
				t.Errorf("namespaceSelector.matchNames = %v, want the release namespace only", spaces)
			}
			wantEndpoints := []any{map[string]any{"port": "metrics", "path": "/metrics"}}
			if endpoints, _, _ := unstructured.NestedSlice(sm.Object, "spec", "endpoints"); !reflect.DeepEqual(endpoints, wantEndpoints) {
				t.Errorf("endpoints = %v, want %v", endpoints, wantEndpoints)
			}
			selector, _, _ := unstructured.NestedStringMap(sm.Object, "spec", "selector", "matchLabels")
			if len(selector) == 0 {
				t.Fatal("the ServiceMonitor has no selector: it would scrape every Service of the namespace")
			}

			scraped := 0
			for _, svc := range objs {
				if svc.GetKind() != "Service" {
					continue
				}
				_, isMetrics := pods[svc.GetName()]
				if got := selects(selector, svc.GetLabels()); got != isMetrics {
					t.Errorf("the ServiceMonitor selects Service %s: %v, want %v", svc.GetName(), got, isMetrics)
				}
				if !isMetrics {
					continue
				}
				scraped++
				if svc.GetNamespace() != ns {
					t.Errorf("Service %s is in %q, want the release namespace", svc.GetName(), svc.GetNamespace())
				}
				ports, _, _ := unstructured.NestedSlice(svc.Object, "spec", "ports")
				wantPorts := []any{map[string]any{"name": "metrics", "port": float64(8081), "targetPort": "metrics"}}
				if !reflect.DeepEqual(ports, wantPorts) {
					t.Errorf("Service %s has ports %v, want %v", svc.GetName(), ports, wantPorts)
				}
				to, _, _ := unstructured.NestedStringMap(svc.Object, "spec", "selector")
				for name, labels := range pods {
					if got := len(to) > 0 && selects(to, labels); got != (name == svc.GetName()) {
						t.Errorf("Service %s sends to the pods behind %s: %v", svc.GetName(), name, got)
					}
				}
			}
			if scraped != len(pods) {
				t.Errorf("%d metrics Services, want %d", scraped, len(pods))
			}
			// The port the Services send to is the one the containers name.
			for _, dep := range objs {
				if dep.GetKind() != "Deployment" {
					continue
				}
				want := map[string]any{"name": "metrics", "containerPort": float64(8081)}
				if got := named(onlyContainer(t, dep)["ports"], "metrics"); !reflect.DeepEqual(got, want) {
					t.Errorf("Deployment %s: metrics port = %v, want %v", dep.GetName(), got, want)
				}
			}
		})
	}
}

// TestMetricsServiceNamesFitALongReleaseName: a Service name holds at most
// 63 characters, and Helm allows a release name of 53. The suffix of a
// metrics Service is added to a name cut short enough to leave room for it,
// so the longest release name still installs with the ServiceMonitor on, the
// two Services keep apart and each still ends in its suffix.
func TestMetricsServiceNamesFitALongReleaseName(t *testing.T) {
	requireHelm(t)
	const ns, maxName = "olorin-system", 63
	for _, tt := range []struct {
		what, name string
	}{
		{"the longest release name", strings.Repeat("r", 53)},
		{"a cut that ends in a hyphen", strings.Repeat("r", 48) + "-" + strings.Repeat("s", 4)},
		{"a release name that holds the chart name", strings.Repeat("r", 47) + "olorin"},
	} {
		t.Run(tt.what, func(t *testing.T) {
			args := []string{"template", tt.name, "olorin", "--namespace", ns, "--set", "tokens.existingSecret=" + secretName,
				"--set", "metrics.serviceMonitor.enabled=true"}
			out, err := helm(t, append(args, withSlackOr(t, true)...)...)
			if err != nil {
				t.Fatalf("helm template: %v", err)
			}
			objs := objects(t, out)
			sm := ofKind(objs, "ServiceMonitor")
			if sm == nil {
				t.Fatal("no ServiceMonitor rendered")
			}
			selector, _, _ := unstructured.NestedStringMap(sm.Object, "spec", "selector", "matchLabels")
			seen := map[string]bool{}
			var scraped []string
			for _, svc := range objs {
				if svc.GetKind() != "Service" {
					continue
				}
				name := svc.GetName()
				if len(name) > maxName {
					t.Errorf("Service %s has a name of %d characters, want at most %d", name, len(name), maxName)
				}
				if problems := validation.IsDNS1035Label(name); len(problems) != 0 {
					t.Errorf("Service %s: %v", name, problems)
				}
				if seen[name] {
					t.Errorf("two Services are named %s", name)
				}
				seen[name] = true
				if selects(selector, svc.GetLabels()) {
					scraped = append(scraped, name)
				}
			}
			if len(scraped) != 2 {
				t.Fatalf("the ServiceMonitor selects %v, want the two metrics Services", scraped)
			}
			slack := 0
			for _, name := range scraped {
				if strings.Contains(name, "--") || !strings.HasSuffix(name, "-metrics") {
					t.Errorf("metrics Service %s: want a name that ends in -metrics after a single hyphen", name)
				}
				if strings.HasSuffix(name, "-slack-metrics") {
					slack++
				}
			}
			if slack != 1 {
				t.Errorf("%d of the metrics Services %v end in -slack-metrics, want one", slack, scraped)
			}
		})
	}
}

// TestMonitoringLabels: the labels a Prometheus or a Grafana sidecar selects
// by are added to the chart's own as strings. A chart label is never
// replaced, no key is written twice, and the dashboard carries the sidecar's
// default label unless the values say otherwise.
func TestMonitoringLabels(t *testing.T) {
	requireHelm(t)
	text := renderText(t, "any", "-f", valuesText(t, `metrics:
  serviceMonitor:
    enabled: true
    labels:
      release: kube-prometheus-stack
      tier: 1
      app.kubernetes.io/name: another
  prometheusRule:
    enabled: true
    labels:
      release: kube-prometheus-stack
      role: alert-rules
      watched: true
  dashboard:
    enabled: true
    labels:
      grafana_dashboard: "2"
      team: sre
`))
	for _, d := range documents(text) {
		var m map[string]any
		if err := yaml.UnmarshalStrict([]byte(d), &m); err != nil {
			t.Errorf("a document does not decode strictly (a key written twice?): %v\n%s", err, d)
		}
	}
	objs := objects(t, text)
	own := one(t, objs, "Service", release).GetLabels()
	if len(own) == 0 {
		t.Fatal("test setup: the webhook Service has no labels")
	}
	with := func(extra map[string]string) map[string]string {
		out := maps.Clone(own)
		maps.Copy(out, extra)
		return out
	}
	tests := []struct {
		kind, name string
		want       map[string]string
	}{
		{"ServiceMonitor", release, with(map[string]string{"release": "kube-prometheus-stack", "tier": "1"})},
		{"PrometheusRule", release, with(map[string]string{"release": "kube-prometheus-stack", "role": "alert-rules", "watched": "true"})},
		{"ConfigMap", dashboardName, with(map[string]string{"grafana_dashboard": "2", "team": "sre"})},
	}
	for _, tt := range tests {
		if got := one(t, objs, tt.kind, tt.name).GetLabels(); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s %s has labels %v, want %v", tt.kind, tt.name, got, tt.want)
		}
	}

	objs = renderWith(t, "any", "--set", "metrics.serviceMonitor.enabled=true",
		"--set", "metrics.prometheusRule.enabled=true", "--set", "metrics.dashboard.enabled=true")
	for _, tt := range tests {
		want := maps.Clone(own)
		if tt.kind == "ConfigMap" {
			want["grafana_dashboard"] = "1"
		}
		if got := one(t, objs, tt.kind, tt.name).GetLabels(); !reflect.DeepEqual(got, want) {
			t.Errorf("without values, %s %s has labels %v, want %v", tt.kind, tt.name, got, want)
		}
	}

	// Labels that are not an object do not install.
	for _, object := range []string{"serviceMonitor", "prometheusRule", "dashboard"} {
		value := "metrics." + object + ".labels"
		if err := renderFails(t, "any", "--set", "metrics."+object+".enabled=true", "--set", value+"=team"); !strings.Contains(err, value+" must be an object") {
			t.Errorf("error does not say that %s must be an object: %s", value, err)
		}
	}
}

// alertRule is what the tests pin of an alert: its name, its severity and
// whether it reads a metric of the Slack process.
type alertRule struct {
	name, severity string
	slack          bool
}

// wantAlerts are the alerts of the PrometheusRule, in order. Those of the
// Slack process are rendered only when it runs.
var wantAlerts = []alertRule{
	{"OlorinOperatorAbsent", "critical", false},
	{"OlorinIncidentWritesFailing", "critical", false},
	{"OlorinOpenIncidentLimitReached", "warning", false},
	{"OlorinEvidenceErrors", "warning", false},
	{"OlorinEventListFailing", "warning", false},
	{"OlorinPlaybookNotApplied", "warning", false},
	{"OlorinAssessmentsFailing", "warning", false},
	{"OlorinSlackAbsent", "warning", true},
	{"OlorinSlackDeliveryFailing", "warning", true},
}

var forDuration = regexp.MustCompile(`^[1-9][0-9]*m$`)

// TestPrometheusRuleAlertsOnOlorinsOwnMetrics: the PrometheusRule is one
// object more and changes nothing else. Its alerts are the pinned ones;
// each reads only series Olorin registers, of the release namespace, by
// labels and values the code sets, and says in fixed words what is wrong.
// The alerts on the Slack process exist only when it runs.
func TestPrometheusRuleAlertsOnOlorinsOwnMetrics(t *testing.T) {
	requireHelm(t)
	known := olorinMetrics(t)
	const ns = "olorin-system"
	for _, withSlack := range []bool{false, true} {
		t.Run(fmt.Sprintf("slack=%v", withSlack), func(t *testing.T) {
			base := withSlackOr(t, withSlack)
			off := renderText(t, ns, base...)
			on := renderText(t, ns, append(slices.Clone(base), "--set", "metrics.prometheusRule.enabled=true")...)
			if added, removed := docDiff(t, off, on); !slices.Equal(added, []string{"PrometheusRule/" + release}) || len(removed) != 0 {
				t.Errorf("the PrometheusRule adds %v and changes %v, want one object added and nothing changed", added, removed)
			}
			rule := one(t, objects(t, on), "PrometheusRule", release)
			if rule.GetAPIVersion() != monitoringGroup || rule.GetNamespace() != ns {
				t.Errorf("PrometheusRule is %s in %q, want %s in the release namespace", rule.GetAPIVersion(), rule.GetNamespace(), monitoringGroup)
			}

			var got []alertRule
			groups, _, _ := unstructured.NestedSlice(rule.Object, "spec", "groups")
			groupNames := map[string]bool{}
			for _, g := range groups {
				g := g.(map[string]any)
				name, _ := g["name"].(string)
				if name == "" || groupNames[name] {
					t.Errorf("group name %q is empty or used twice", name)
				}
				groupNames[name] = true
				rules, _ := g["rules"].([]any)
				if len(rules) == 0 {
					t.Errorf("group %s has no rules", name)
				}
				for _, r := range rules {
					r := r.(map[string]any)
					alert, _ := r["alert"].(string)
					expr, _ := r["expr"].(string)
					severity, _, _ := unstructured.NestedString(r, "labels", "severity")
					a := alertRule{name: alert, severity: severity}
					for _, m := range checkExpr(t, alert, expr, known, `="`+ns+`"`) {
						a.slack = a.slack || strings.HasPrefix(m, "olorin_slack_")
						if strings.HasPrefix(m, "olorin_slack_") != strings.Contains(name, "slack") {
							t.Errorf("%s reads %s in group %s: the Slack process's metrics belong in its own group", alert, m, name)
						}
					}
					got = append(got, a)
					if f, ok := r["for"]; ok {
						if s, _ := f.(string); !forDuration.MatchString(s) {
							t.Errorf("%s: for = %v, want minutes such as 10m", alert, f)
						}
					}
					for _, k := range []string{"summary", "description"} {
						text, _, _ := unstructured.NestedString(r, "annotations", k)
						if text == "" || text != strings.TrimSpace(text) || strings.Contains(text, "{{") {
							t.Errorf("%s: annotation %s = %q, want fixed text without surrounding space", alert, k, text)
						}
					}
					for k := range r {
						if !slices.Contains([]string{"alert", "expr", "for", "labels", "annotations"}, k) {
							t.Errorf("%s has an unknown field %s", alert, k)
						}
					}
				}
			}
			var want []alertRule
			for _, a := range wantAlerts {
				if withSlack || !a.slack {
					want = append(want, a)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("alerts = %+v, want %+v", got, want)
			}
		})
	}
}

// dashboard is what the tests read of the Grafana dashboard.
type dashboard struct {
	UID        string `json:"uid"`
	Title      string `json:"title"`
	Inputs     []any  `json:"__inputs"`
	Templating struct {
		List []struct {
			Name  string `json:"name"`
			Type  string `json:"type"`
			Query any    `json:"query"`
		} `json:"list"`
	} `json:"templating"`
	Panels []struct {
		ID         int    `json:"id"`
		Type       string `json:"type"`
		Title      string `json:"title"`
		Datasource struct {
			Type string `json:"type"`
			UID  string `json:"uid"`
		} `json:"datasource"`
		GridPos struct{ H, W, X, Y int } `json:"gridPos"`
		Targets []struct {
			RefID        string `json:"refId"`
			Expr         string `json:"expr"`
			LegendFormat string `json:"legendFormat"`
		} `json:"targets"`
		Panels []any `json:"panels"`
	} `json:"panels"`
}

// legendLabel is a label a legend prints, in Grafana's {{label}} form, which
// is also what a Helm template would try to evaluate.
var legendLabel = regexp.MustCompile(`\{\{\s*([A-Za-z_]+)\s*\}\}`)

// TestDashboard: the dashboard is one ConfigMap more, labelled for the
// Grafana sidecar, and holds the dashboard file byte for byte, so Grafana's
// own {{label}} legends survive the render. Every panel reads the chosen
// data source, has its own place on the grid, and queries only series
// Olorin registers, in the chosen namespaces, by labels the metrics have.
func TestDashboard(t *testing.T) {
	requireHelm(t)
	known := olorinMetrics(t)
	file, err := os.ReadFile(filepath.Join("olorin", "dashboards", dashboardFile))
	if err != nil {
		t.Fatal(err)
	}

	for _, withSlack := range []bool{false, true} {
		base := withSlackOr(t, withSlack)
		off := renderText(t, "any", base...)
		on := renderText(t, "any", append(slices.Clone(base), "--set", "metrics.dashboard.enabled=true")...)
		if added, removed := docDiff(t, off, on); !slices.Equal(added, []string{"ConfigMap/" + dashboardName}) || len(removed) != 0 {
			t.Errorf("the dashboard adds %v and changes %v, want one ConfigMap added and nothing changed", added, removed)
		}
		cm := one(t, objects(t, on), "ConfigMap", dashboardName)
		if cm.GetNamespace() != "any" || cm.GetLabels()["grafana_dashboard"] != "1" {
			t.Errorf("dashboard ConfigMap in %q with labels %v, want the release namespace and grafana_dashboard=1", cm.GetNamespace(), cm.GetLabels())
		}
		data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
		if len(data) != 1 || data[dashboardFile] != string(file) {
			t.Errorf("the ConfigMap does not hold exactly %s as it is in the chart (keys %v, sha256 %s, want %s)",
				dashboardFile, slices.Sorted(maps.Keys(data)), sha([]byte(data[dashboardFile])), sha(file))
		}
	}

	var d dashboard
	dec := json.NewDecoder(bytes.NewReader(file))
	if err := dec.Decode(&d); err != nil {
		t.Fatalf("%s is not JSON: %v", dashboardFile, err)
	}
	if dec.More() {
		t.Errorf("%s holds more than one JSON value", dashboardFile)
	}
	if d.UID != "olorin" || d.Title != "Olorin" {
		t.Errorf("uid %q, title %q, want olorin and Olorin", d.UID, d.Title)
	}
	// A sidecar does not ask for inputs: the data source is a variable.
	if d.Inputs != nil {
		t.Error("the dashboard declares __inputs, which only the import dialogue resolves")
	}
	variables := map[string]string{}
	for _, v := range d.Templating.List {
		variables[v.Name] = v.Type
		if q, _ := json.Marshal(v.Query); v.Name == "namespace" {
			for _, m := range metricUse.FindAllStringSubmatch(string(q), -1) {
				if _, ok := known[m[1]]; !ok {
					t.Errorf("the namespace variable reads %s, which is not a metric Olorin registers", m[1])
				}
			}
		}
	}
	if want := map[string]string{"datasource": "datasource", "namespace": "query"}; !maps.Equal(variables, want) {
		t.Errorf("variables = %v, want %v", variables, want)
	}

	ids := map[int]bool{}
	taken := map[[2]int]string{} // grid cell -> panel
	queries := 0
	for _, p := range d.Panels {
		if p.ID == 0 || ids[p.ID] {
			t.Errorf("panel %q: id %d is missing or used twice", p.Title, p.ID)
		}
		ids[p.ID] = true
		if p.Title == "" {
			t.Errorf("panel %d has no title", p.ID)
		}
		g := p.GridPos
		if g.W < 1 || g.H < 1 || g.X < 0 || g.Y < 0 || g.X+g.W > 24 {
			t.Errorf("panel %q: grid position %+v does not lie on the 24 columns", p.Title, g)
		}
		for x := g.X; x < g.X+g.W; x++ {
			for y := g.Y; y < g.Y+g.H; y++ {
				if other, ok := taken[[2]int{x, y}]; ok && other != p.Title {
					t.Errorf("panels %q and %q overlap at column %d, row %d", other, p.Title, x, y)
				}
				taken[[2]int{x, y}] = p.Title
			}
		}
		if p.Type == "row" {
			if len(p.Targets) != 0 || len(p.Panels) != 0 {
				t.Errorf("row %q holds queries or collapsed panels", p.Title)
			}
			continue
		}
		if p.Datasource.Type != "prometheus" || p.Datasource.UID != "${datasource}" {
			t.Errorf("panel %q reads data source %+v, want the datasource variable", p.Title, p.Datasource)
		}
		if len(p.Targets) == 0 {
			t.Errorf("panel %q has no query", p.Title)
		}
		refs := map[string]bool{}
		for _, target := range p.Targets {
			if target.RefID == "" || refs[target.RefID] {
				t.Errorf("panel %q: refId %q is missing or used twice", p.Title, target.RefID)
			}
			refs[target.RefID] = true
			queries++
			labels := map[string]bool{}
			for _, m := range checkExpr(t, "panel "+p.Title, target.Expr, known, `=~"$namespace"`) {
				for _, l := range known[m] {
					labels[l] = true
				}
			}
			for _, l := range legendLabel.FindAllStringSubmatch(target.LegendFormat, -1) {
				if !labels[l[1]] {
					t.Errorf("panel %q: the legend %q prints %s, which the query's metrics do not have", p.Title, target.LegendFormat, l[1])
				}
			}
		}
	}
	if queries == 0 {
		t.Error("the dashboard has no query")
	}
	if !legendLabel.Match(file) {
		t.Error("test setup: no legend of the dashboard prints a label, so the render is not shown to keep {{label}}")
	}
}

// everythingOn are the arguments that switch on everything the chart can
// render, for services in the namespaces given.
func everythingOn(t *testing.T, namespaces ...string) []string {
	t.Helper()
	values := valuesText(t, `config:
  triage:
    enabled: true
    logs:
      enabled: true
  evidence:
    prometheus:
      url: https://prometheus.internal:9090
      caFile: `+caFile+`
  advisor:
    url: https://model.internal/v1
    model: qwen-27b
    caFile: `+caFile+`
    agent:
      enabled: true
      logs: true
  slack:
    channel: `+slackChannel+`
    tokenFile: `+slackTokenFile+`
slack:
  enabled: true
  existingSecret: `+slackSecret+`
caBundle:
  existingConfigMap: `+caConfigMap+`
metrics:
  serviceMonitor:
    enabled: true
  prometheusRule:
    enabled: true
  dashboard:
    enabled: true
`)
	return append([]string{"-f", valuesFile(t, namespaces), "-f", values}, knowledgeArgs(testKnowledge)...)
}

// TestEverythingOn: with every switch on the chart lints, renders the known
// objects and no other, keeps all of them in the release namespace but the
// target Role and its binding, has no cluster-wide RBAC, and its
// configuration loads in the operator with every feature on.
func TestEverythingOn(t *testing.T) {
	requireHelm(t)
	args := everythingOn(t, "team-a")
	if out, err := helm(t, append([]string{"lint", "olorin", "--set", "tokens.existingSecret=" + secretName}, args...)...); err != nil {
		t.Fatalf("helm lint: %v\n%s", err, out)
	}
	text := renderText(t, "any", args...)
	objs := objects(t, text)
	want := sorted(operatorObjects, knowledgeObjects, slackObjects, []string{
		"ConfigMap/" + dashboardName, "PrometheusRule/" + release, "Service/" + metricsName,
		"Service/" + slackMetricsName, "ServiceMonitor/" + release,
	})
	if got := kindNames(objs); !slices.Equal(got, want) {
		t.Errorf("objects = %v, want %v", got, want)
	}
	for _, kind := range []string{"ClusterRole", "ClusterRoleBinding"} {
		if strings.Contains(text, "kind: "+kind) {
			t.Errorf("rendered output contains a %s", kind)
		}
	}
	for _, o := range objs {
		isTarget := (o.GetKind() == "Role" || o.GetKind() == "RoleBinding") && o.GetName() == targetName
		if wantNS := map[bool]string{true: "team-a", false: "any"}[isTarget]; o.GetNamespace() != wantNS {
			t.Errorf("%s %s is in namespace %q, want %q", o.GetKind(), o.GetName(), o.GetNamespace(), wantNS)
		}
	}
	cfg, text := loadConfig(t, objs)
	switch {
	case cfg.Triage == nil || cfg.Triage.Logs == nil:
		t.Errorf("triage and its logs are not on:\n%s", text)
	case cfg.Advisor == nil || cfg.Advisor.Agent == nil || !cfg.Advisor.Agent.Logs:
		t.Errorf("the agent and its logs are not on:\n%s", text)
	case cfg.Prometheus == nil || cfg.Slack == nil:
		t.Errorf("Prometheus or Slack is missing:\n%s", text)
	}
}

// TestEverythingOnIsAccepted: with every switch on, a real API server
// accepts every object of the kinds it knows. The ServiceMonitor and the
// PrometheusRule are the Prometheus Operator's, whose CRDs are not installed
// here; their fields are checked by the tests above.
func TestEverythingOnIsAccepted(t *testing.T) {
	requireHelm(t)
	_, _, c := testenv.Start(t)
	ns, target := testenv.Namespace(t, c), testenv.Namespace(t, c)
	created := 0
	for _, o := range renderWith(t, ns, everythingOn(t, target)...) {
		if o.GetAPIVersion() == monitoringGroup {
			continue
		}
		if err := c.Create(context.Background(), o); err != nil {
			t.Errorf("create %s %s: %v", o.GetKind(), o.GetName(), err)
		}
		created++
	}
	if want := len(operatorObjects) + len(knowledgeObjects) + len(slackObjects) + 3; created != want {
		t.Errorf("%d objects sent to the API server, want %d", created, want)
	}
}

// TestOperatorMayAnnotateIncidents: `olorin reinvestigate`, run in the
// operator pod, sets an annotation on an Incident with a merge patch, so the
// operator's own Role must allow that verb on Incidents in the release
// namespace, and on nothing else there that the command does not touch.
func TestOperatorMayAnnotateIncidents(t *testing.T) {
	requireHelm(t)
	_, _, admin := testenv.Start(t)
	ctx := context.Background()
	ns, target := testenv.Namespace(t, admin), testenv.Namespace(t, admin)
	objs := renderWith(t, ns, append([]string{"-f", valuesFile(t, []string{target})}, knowledgeArgs(testKnowledge)...)...)
	for _, kind := range []string{"ServiceAccount", "Role", "RoleBinding"} {
		o := inNamespace(objs, kind, ns)
		if o == nil {
			t.Fatalf("chart renders no %s in the release namespace", kind)
		}
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("create %s: %v", kind, err)
		}
	}
	// The authorizer learns of the new Role and RoleBinding a moment later.
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if allowed(t, admin, ns, release, ns, "get", "olorin.io", "incidents", "") {
			break
		}
	}
	for _, verb := range []string{"get", "patch"} {
		if !allowed(t, admin, ns, release, ns, verb, "olorin.io", "incidents", "") {
			t.Errorf("the operator's ServiceAccount may not %s Incidents in the release namespace: `olorin reinvestigate` fails in the pod", verb)
		}
	}
	for _, m := range []struct{ group, resource string }{{"", "secrets"}, {"", "configmaps"}, {"", "pods"}, {"apps", "deployments"}} {
		if allowed(t, admin, ns, release, ns, "patch", m.group, m.resource, "") {
			t.Errorf("the operator's ServiceAccount may patch %s in the release namespace", m.resource)
		}
	}
	if allowed(t, admin, ns, release, target, "patch", "olorin.io", "incidents", "") {
		t.Error("the operator's ServiceAccount may patch Incidents in a service namespace")
	}
}

// chartWithValuesOf030 copies the chart and replaces its values.yaml with
// the one of 0.3.0. That is what `helm upgrade --reuse-values` renders for a
// release installed from 0.3.0: Helm then takes the values of the old
// release and none of the defaults of the new chart, so every value that is
// new in this chart (caBundle, metrics) is absent.
func chartWithValuesOf030(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("olorin")); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(filepath.Join("testdata", "values-0.3.0.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "values.yaml"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestRendersWithTheValuesOf030: the chart renders with the values of a
// 0.3.0 release, as `helm upgrade --reuse-values` gives them to it. With
// nothing new set it renders what its own defaults render; each new value
// set alone, as the README's commands do, works without its siblings.
func TestRendersWithTheValuesOf030(t *testing.T) {
	requireHelm(t)
	chart := chartWithValuesOf030(t)
	old := func(t *testing.T, extra ...string) string {
		t.Helper()
		args := append([]string{"template", release, chart, "--namespace", "any",
			"--set", "tokens.existingSecret=" + secretName}, extra...)
		out, err := helm(t, args...)
		if err != nil {
			t.Fatalf("helm template with the values of 0.3.0: %v", err)
		}
		return out
	}
	knowledge := knowledgeArgs(testKnowledge)

	t.Run("nothing new", func(t *testing.T) {
		if got, want := old(t), renderText(t, "any"); got != want {
			added, removed := docDiff(t, want, got)
			t.Errorf("the values of 0.3.0 change %v into %v, want the render of the defaults", removed, added)
		}
	})

	t.Run("absent and null", func(t *testing.T) {
		want := renderText(t, "any")
		for _, values := range []string{
			"caBundle: null\nmetrics: null\n",
			"caBundle: {existingConfigMap: null, key: null}\n",
			"metrics: {serviceMonitor: null, prometheusRule: null, dashboard: null}\n",
			"metrics: {serviceMonitor: {enabled: null, labels: null}}\n",
		} {
			if got := renderText(t, "any", "-f", valuesText(t, values)); got != want {
				t.Errorf("with %q the chart does not render what its defaults render", values)
			}
		}
	})

	// README, "CA bundle".
	t.Run("ca bundle", func(t *testing.T) {
		args := append(slices.Clone(knowledge), "--set", "caBundle.existingConfigMap="+caConfigMap,
			"--set", "config.evidence.prometheus.caFile="+caFile)
		op := one(t, objects(t, old(t, args...)), "Deployment", release)
		want := map[string]any{"name": "ca", "configMap": map[string]any{
			"name":  caConfigMap,
			"items": []any{map[string]any{"key": "ca.crt", "path": filepath.Base(caFile)}},
		}}
		if got := named(podSpec(t, op)["volumes"], "ca"); !reflect.DeepEqual(got, want) {
			t.Errorf("ca volume = %v, want %v", got, want)
		}
		if got, want := old(t, args...), renderText(t, "any", args...); got != want {
			t.Error("the CA bundle over the values of 0.3.0 does not render what it renders over the defaults")
		}
	})

	// Without the ConfigMap the caFile still fails the render, by name.
	t.Run("ca file without a bundle", func(t *testing.T) {
		_, err := helm(t, "template", release, chart, "--namespace", "any", "--set", "tokens.existingSecret="+secretName,
			"--set", "config.evidence.prometheus.caFile="+caFile)
		if err == nil || !strings.Contains(err.Error(), "set caBundle.existingConfigMap") {
			t.Errorf("helm template = %v, want the error that names caBundle.existingConfigMap", err)
		}
	})

	// README, "Slack".
	t.Run("slack", func(t *testing.T) {
		args := append(slices.Clone(knowledge), "--set", "slack.enabled=true", "--set", "slack.existingSecret="+slackSecret,
			"--set", "config.slack.channel="+slackChannel, "--set", "config.slack.tokenFile="+slackTokenFile)
		if got, want := old(t, args...), renderText(t, "any", args...); got != want {
			t.Error("Slack over the values of 0.3.0 does not render what it renders over the defaults")
		}
	})

	for _, object := range []string{"serviceMonitor", "prometheusRule", "dashboard"} {
		t.Run(object, func(t *testing.T) {
			args := []string{"--set", "metrics." + object + ".enabled=true"}
			if got, want := old(t, args...), renderText(t, "any", args...); got != want {
				t.Errorf("metrics.%s.enabled over the values of 0.3.0 does not render what it renders over the defaults", object)
			}
		})
	}

	// The fixture is the values file of 0.3.0 and holds none of the new values.
	var values map[string]any
	raw, err := os.ReadFile(filepath.Join("testdata", "values-0.3.0.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"caBundle", "metrics"} {
		if _, ok := values[key]; ok {
			t.Errorf("testdata/values-0.3.0.yaml holds %s, which 0.3.0 did not have", key)
		}
	}
}
