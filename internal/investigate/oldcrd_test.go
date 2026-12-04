package investigate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/testenv"
)

// chartCRD is the chart's Incident CRD.
func chartCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "charts", "olorin", "crds", "olorin.meal.github.io_incidents.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(b, &crd); err != nil {
		t.Fatal(err)
	}
	return &crd
}

// stage1CRD is the chart's Incident CRD with status.investigation removed from
// its schema: what a cluster still has when the CRD was not applied on upgrade.
func stage1CRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := chartCRD(t)
	for i := range crd.Spec.Versions {
		status := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"]
		if _, ok := status.Properties["investigation"]; !ok {
			t.Fatal("test setup: the generated CRD has no status.investigation")
		}
		delete(status.Properties, "investigation")
		crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"] = status
	}
	return crd
}

// oldCRDHarness runs a harness against an API server of its own whose
// Incident CRD lacks status.investigation.
func oldCRDHarness(t *testing.T) *harness {
	t.Helper()
	cfg, c := envWithCRD(t, stage1CRD(t))
	know, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, rest: cfg, c: c, ns: testenv.Namespace(t, c), clock: &clock{t: clockStart},
		cfg:  newHarnessConfig(),
		know: know,
		prom: &stub{name: evidence.SourcePrometheus, values: healthy},
		kube: &stub{name: evidence.SourceKubernetes, values: healthy},
	}
	// Registered after env.Stop's cleanup, so it runs first.
	t.Cleanup(func() {
		if h.stopped != nil {
			h.stopped()
		}
	})
	return h
}

// envWithCRD starts an API server of its own with crd as the Incident CRD.
// The shared server cannot be used: replacing its CRD would change what every
// other test sees.
func envWithCRD(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) (*rest.Config, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run `make test-envtest` to run tests that need an API server")
	}
	// Never an existing cluster, whatever USE_EXISTING_CLUSTER says: this
	// would replace a real cluster's Incident CRD with the pruned one.
	local := false
	env := &envtest.Environment{
		CRDs:               []*apiextensionsv1.CustomResourceDefinition{crd},
		UseExistingCluster: &local,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return cfg, c
}

// TestOldCRDIsReported: with a CRD that prunes status.investigation the
// status patch succeeds but stores nothing. The run must fail with an error
// that says how to fix it, must not be counted as written, and is retried.
func TestOldCRDIsReported(t *testing.T) {
	h := oldCRDHarness(t)

	t.Run("the error names the CRD and the command", func(t *testing.T) {
		h.create("inc-direct")
		reg := prometheus.NewRegistry()
		r := &Reconciler{
			Client: h.c, reader: h.c, Config: h.cfg, Knowledge: h.know,
			Sources: map[string]evidence.LiveSource{evidence.SourcePrometheus: h.prom, evidence.SourceKubernetes: h.kube},
			Now:     h.clock.Now, Metrics: NewMetrics(reg),
		}
		h.metrics = r.Metrics
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: h.ns, Name: "inc-direct"}})
		if err == nil {
			t.Fatal("Reconcile succeeded although the investigation was not stored")
		}
		for _, want := range []string{"Incident CRD", "older than this operator", "kubectl apply --server-side -f charts/olorin/crds/"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
		if got := h.written(); got != 0 {
			t.Errorf("investigations counted = %v, want 0", got)
		}
		if inv := h.get("inc-direct").Status.Investigation; inv != nil {
			t.Fatalf("test setup: the API server stored an investigation: %+v", inv)
		}
	})

	t.Run("under a manager the run is retried and never counted", func(t *testing.T) {
		base := h.prom.callCount()
		h.start()
		h.create("inc-managed")
		// The manager runs inc-direct and inc-managed once each; more runs
		// than that are retries.
		one := len(playbookOrder) - 1 // Prometheus queries of one run
		eventually(t, "a retried run", func() string {
			if n := h.prom.callCount() - base; n < 3*one {
				return fmt.Sprintf("%d prometheus calls since the start, want at least %d", n, 3*one)
			}
			return ""
		})
		if got := h.written(); got != 0 {
			t.Errorf("investigations counted = %v, want 0", got)
		}
		if inv := h.get("inc-managed").Status.Investigation; inv != nil {
			t.Errorf("investigation stored: %+v", inv)
		}
	})
}
