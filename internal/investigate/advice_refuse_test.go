package investigate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/collect/prom"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/testenv"
)

// promHits serves one Prometheus range-query body from testdata/prometheus
// and counts the HTTP requests it receives.
func promHits(t *testing.T, file string) (evidence.LiveSource, *atomic.Int32) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "testdata", "prometheus", file))
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return &prom.Source{URL: srv.URL}, &hits
}

// configIn is the test configuration with demo-worker running in ns.
func configIn(ns string) *config.Config {
	cfg := newHarnessConfig()
	cfg.Sources[0].Services[0].Namespace = ns
	return cfg
}

// directAdvice is an advice controller called without a manager, reading
// the API server directly, as TestAdviceOldCRD does.
type directAdvice struct {
	t     *testing.T
	c     client.Client
	w     client.WithWatch // for interceptors
	ns    string
	know  *Knowledge
	model *modelServer
	hits  *atomic.Int32
	kube  *counting
	r     *AdviceReconciler
}

func newDirectAdvice(t *testing.T, promFile string) *directAdvice {
	t.Helper()
	_, rest, c := testenv.Start(t)
	know, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	w, err := client.NewWithWatch(rest, client.Options{Scheme: c.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	d := &directAdvice{t: t, c: c, w: w, ns: testenv.Namespace(t, c), know: know, model: newModel(t, replay(t))}
	src, hits := promHits(t, promFile)
	d.hits = hits
	d.kube = &counting{LiveSource: &kube.Source{Reader: c}}
	d.r = &AdviceReconciler{
		Client: c, reader: c, Config: configIn(d.ns), Knowledge: know,
		Sources: map[string]evidence.LiveSource{evidence.SourcePrometheus: src, evidence.SourceKubernetes: d.kube},
		Advisor: &advisor.Client{URL: d.model.URL, Model: "recorded"},
		Now:     time.Now, Metrics: NewMetrics(prometheus.NewRegistry()),
	}
	return d
}

// incident creates a firing incident of the named scenario, stores the
// scenario's investigation changed by change, and returns its key.
func (d *directAdvice) incident(name, scenario string, change func(*v1alpha1.Incident)) client.ObjectKey {
	d.t.Helper()
	s := loadScenario(d.t, scenario)
	inc := &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: d.ns, Name: name},
		Spec: v1alpha1.IncidentSpec{
			Source: sourceName, Cluster: "demo", Environment: s.Alert.Environment, AlertName: s.Alert.Name, Service: s.Alert.Service,
			Fingerprint: name, StartsAt: metav1.NewTime(captureEnd.Add(-10 * time.Minute)), State: v1alpha1.StateFiring,
			FirstReceivedAt: metav1.NewTime(captureEnd), LastReceivedAt: metav1.NewTime(captureEnd),
		},
	}
	if change != nil {
		change(inc)
	}
	status := scenarioInvestigation(d.t, d.know, scenario, d.ns)
	if err := d.c.Create(context.Background(), inc); err != nil {
		d.t.Fatal(err)
	}
	inc.Status.Investigation = status
	if change != nil {
		change(inc)
	}
	if err := d.c.Status().Update(context.Background(), inc); err != nil {
		d.t.Fatal(err)
	}
	return client.ObjectKeyFromObject(inc)
}

func (d *directAdvice) reconcile(ctx context.Context, key client.ObjectKey) error {
	d.t.Helper()
	_, err := d.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	return err
}

func (d *directAdvice) get(key client.ObjectKey) v1alpha1.Incident {
	d.t.Helper()
	var inc v1alpha1.Incident
	if err := d.c.Get(context.Background(), key, &inc); err != nil {
		d.t.Fatal(err)
	}
	return inc
}

// TestAdviceRefusesATamperedRecord: the target and window of the reads come
// from configuration and the clock, never from status. A record whose stored
// target or window disagrees is not assessed: nothing is read, the model is
// not asked and no advice is written.
func TestAdviceRefusesATamperedRecord(t *testing.T) {
	injection := `x"}) or max by (client) (up{job!="`
	for _, tc := range []struct {
		name   string
		change func(*v1alpha1.Incident)
	}{
		{"a namespace that is a query", func(inc *v1alpha1.Incident) {
			if inv := inc.Status.Investigation; inv != nil {
				inv.Target.Namespace = injection
			}
		}},
		{"another deployment", func(inc *v1alpha1.Incident) {
			if inv := inc.Status.Investigation; inv != nil {
				inv.Target.Deployment = "demo-backend"
			}
		}},
		{"an inverted window", func(inc *v1alpha1.Incident) {
			if inv := inc.Status.Investigation; inv != nil {
				inv.Window.Start, inv.Window.End = inv.Window.End, inv.Window.Start
			}
		}},
		{"a five-year window", func(inc *v1alpha1.Incident) {
			if inv := inc.Status.Investigation; inv != nil {
				inv.Window.Start = metav1.NewTime(inv.Window.End.AddDate(-5, 0, 0))
			}
		}},
		{"a window ending in the future", func(inc *v1alpha1.Incident) {
			if inv := inc.Status.Investigation; inv != nil {
				end := time.Now().Add(time.Hour).Truncate(time.Second)
				inv.Window.Start, inv.Window.End = metav1.NewTime(end.Add(-15*time.Minute)), metav1.NewTime(end)
			}
		}},
		{"a service that is not configured", func(inc *v1alpha1.Incident) { inc.Spec.Service = "demo-backend" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDirectAdvice(t, "range-table.json")
			key := d.incident("inc-tampered", "b-pool", tc.change)
			for range 2 {
				if err := d.reconcile(context.Background(), key); err != nil {
					t.Fatal(err)
				}
			}
			if n := d.hits.Load(); n != 0 {
				t.Errorf("prometheus requests = %d, want none", n)
			}
			if n := d.kube.calls.Load(); n != 0 {
				t.Errorf("kubernetes reads = %d, want none", n)
			}
			if got := d.model.requests(); len(got) != 0 {
				t.Errorf("model requests = %v, want none", got)
			}
			if adv := d.get(key).Status.Investigation.Advice; adv != nil {
				t.Errorf("advice written: %+v", adv)
			}
		})
	}
	// A stored decision is only ever looked up in the catalogue: a query ID
	// outside it is never read.
	t.Run("a decision query outside the catalogue", func(t *testing.T) {
		d := newDirectAdvice(t, "range-table.json")
		key := d.incident("inc-decision", "b-pool", func(inc *v1alpha1.Incident) {
			if inv := inc.Status.Investigation; inv != nil {
				inv.Decision.QueryID = injection
			}
		})
		if err := d.reconcile(context.Background(), key); err != nil {
			t.Fatal(err)
		}
		if n := d.hits.Load(); n != 0 {
			t.Errorf("prometheus requests = %d, want none", n)
		}
		if n := d.kube.calls.Load(); n != 0 {
			t.Errorf("kubernetes reads = %d, want none", n)
		}
		if adv := d.get(key).Status.Investigation.Advice; adv == nil || len(adv.Reads) != 0 {
			t.Errorf("advice = %+v, want one without reads", adv)
		}
	})
	// The same rig with an untouched record reads and asks: the counters above
	// would have seen the requests.
	t.Run("control", func(t *testing.T) {
		d := newDirectAdvice(t, "range-table.json")
		key := d.incident("inc-control", "b-pool", nil)
		if err := d.reconcile(context.Background(), key); err != nil {
			t.Fatal(err)
		}
		if n := d.hits.Load(); n != 1 {
			t.Errorf("prometheus requests = %d, want the playbook's read", n)
		}
		if got := d.model.requests(); len(got) != 2 {
			t.Errorf("model requests = %v, want both steps", got)
		}
		if adv := d.get(key).Status.Investigation.Advice; adv == nil || adv.State != v1alpha1.AdviceComplete {
			t.Errorf("advice = %+v, want Complete", adv)
		}
	})
}

// TestAdviceKeptAfterResolve: the first write of a finished assessment fails
// (constructed) and the incident resolves before the retry. The kept result
// is still written, once, and the model is not asked again.
func TestAdviceKeptAfterResolve(t *testing.T) {
	d := newDirectAdvice(t, "range-table.json")
	var patches atomic.Int32
	d.r.Client = interceptor.NewClient(d.w, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if patches.Add(1) == 1 {
				// Constructed: the API server refuses the first write.
				return apierrors.NewServiceUnavailable("injected")
			}
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
	})
	key := d.incident("inc-kept", "b-pool", nil)
	if err := d.reconcile(context.Background(), key); err == nil {
		t.Fatal("first reconcile: no error, want the injected write failure")
	}

	inc := d.get(key)
	end := metav1.NewTime(time.Now())
	inc.Spec.State, inc.Spec.EndsAt = v1alpha1.StateResolved, &end
	if err := d.c.Update(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := d.reconcile(context.Background(), key); err != nil {
			t.Fatalf("reconcile %d after resolve: %v", i+1, err)
		}
	}

	if adv := d.get(key).Status.Investigation.Advice; adv == nil || adv.State != v1alpha1.AdviceComplete {
		t.Errorf("advice = %+v, want the kept Complete assessment", adv)
	}
	if n := patches.Load(); n != 2 {
		t.Errorf("status patches = %d, want the failed one and one write", n)
	}
	if got := d.model.requests(); !slices.Equal(got, []string{advisor.StepReads, advisor.StepHypotheses}) {
		t.Errorf("model requests = %v, want one pair", got)
	}
}

// TestAdviceUnadvisableLoggedOnce: an incident that cannot be assessed is
// logged once per process, and later events do not read it from the API
// server again.
func TestAdviceUnadvisableLoggedOnce(t *testing.T) {
	d := newDirectAdvice(t, "range-table.json")
	var gets atomic.Int32
	d.r.reader = interceptor.NewClient(d.w, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			gets.Add(1)
			return c.Get(ctx, key, obj, opts...)
		},
	})
	key := d.incident("inc-unadvisable", "b-pool", func(inc *v1alpha1.Incident) {
		if inv := inc.Status.Investigation; inv != nil {
			inv.CatalogRevision = "sha256:000000000000"
		}
	})
	var lines []string
	ctx := ctrl.LoggerInto(context.Background(), capture(&lines))
	for range 2 {
		if err := d.reconcile(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	var noAssessment []string
	for _, l := range lines {
		if strings.Contains(l, "no assessment") {
			noAssessment = append(noAssessment, l)
		}
	}
	if len(noAssessment) != 1 {
		t.Errorf("log lines about the missing assessment = %q, want one", noAssessment)
	}
	if n := gets.Load(); n != 1 {
		t.Errorf("API reads = %d, want one (the first event)", n)
	}
	if got := d.model.requests(); len(got) != 0 {
		t.Errorf("model requests = %v, want none", got)
	}

	// Once the Incident is gone its record is forgotten.
	inc := d.get(key)
	if err := d.c.Delete(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	if err := d.reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}
	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	if n := len(d.r.unusable); n != 0 {
		t.Errorf("unassessable incidents remembered after deletion = %d, want 0", n)
	}
}
