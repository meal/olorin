package investigate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	ns    string
	know  *Knowledge
	model *modelServer
	hits  *atomic.Int32
	kube  *counting
	r     *AdviceReconciler
}

func newDirectAdvice(t *testing.T, promFile string) *directAdvice {
	t.Helper()
	_, _, c := testenv.Start(t)
	know, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	d := &directAdvice{t: t, c: c, ns: testenv.Namespace(t, c), know: know, model: newModel(t, replay(t))}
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
