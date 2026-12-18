// Package operator wires the webhook receiver, the Incident controller and,
// with knowledge, the investigation controller (with its sources: Prometheus,
// the Kubernetes API and, for triage, the incident store and container logs)
// and, with an advisor, the advice controller into one controller-runtime
// manager.
package operator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/collect/incidents"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/collect/logs"
	"github.com/meal/olorin/internal/collect/prom"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/controller"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/receiver"
)

// leaderElectionID names the Lease that elects the controller.
const leaderElectionID = "olorin-controller"

// errAdvisorNeedsKnowledge: the advice controller reads the catalogue.
var errAdvisorNeedsKnowledge = errors.New("advisor requires --knowledge")

// Options configure New.
type Options struct {
	Namespace   string
	Config      *config.Config
	Listener    net.Listener // webhook; nil → listen on WebhookAddr
	WebhookAddr string       // default ":8080"
	MetricsAddr string       // default ":8081"; "0" disables
	HealthAddr  string       // default ":8082"; "" disables
	LeaderElect bool
	Now         func() time.Time // nil → time.Now
	// Knowledge enables the investigation controller; nil → no investigations.
	// Config.Advisor additionally enables the advice controller and needs
	// Knowledge.
	Knowledge *investigate.Knowledge

	// Registerer receives the receiver's and the investigation controller's
	// metrics; nil → controller-runtime's registry, which the metrics endpoint
	// serves. A process that builds several managers (tests) passes a registry
	// of its own, because the same metric names cannot be registered twice.
	Registerer prometheus.Registerer
	// SkipNameValidation lets several managers in one process register the
	// controller under the same name. For tests only.
	SkipNameValidation bool
}

// New builds a manager that runs the controller (leader-elected) and the
// receiver (on every replica, with an uncached client).
func New(restCfg *rest.Config, opts Options) (ctrl.Manager, error) {
	if opts.Namespace == "" {
		return nil, errors.New("namespace is required")
	}
	if opts.Config == nil {
		return nil, errors.New("config is required")
	}
	if opts.Config.Advisor != nil && opts.Knowledge == nil {
		return nil, errAdvisorNeedsKnowledge
	}
	if opts.WebhookAddr == "" {
		opts.WebhookAddr = ":8080"
	}
	if opts.MetricsAddr == "" {
		opts.MetricsAddr = ":8081"
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Registerer == nil {
		opts.Registerer = metrics.Registry
	}

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return nil, err
	}

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: opts.MetricsAddr},
		HealthProbeBindAddress:  opts.HealthAddr,
		Cache:                   cache.Options{DefaultNamespaces: map[string]cache.Config{opts.Namespace: {}}},
		LeaderElection:          opts.LeaderElect,
		LeaderElectionID:        leaderElectionID,
		LeaderElectionNamespace: opts.Namespace,
		// Hand the lease over at once on a clean stop, so a rollout does not
		// wait for it to expire.
		LeaderElectionReleaseOnCancel: true,
		Controller:                    ctrlconfig.Controller{SkipNameValidation: ptr.To(opts.SkipNameValidation)},
	})
	if err != nil {
		return nil, fmt.Errorf("build manager: %w", err)
	}

	reconciler := &controller.IncidentReconciler{Client: mgr.GetClient(), Retention: opts.Config.Retention, Now: opts.Now}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("set up controller: %w", err)
	}

	if opts.Knowledge != nil {
		if err := setupInvestigation(mgr, opts); err != nil {
			return nil, fmt.Errorf("set up investigation controller: %w", err)
		}
	}

	// The receiver writes with a client that reads from the API server, never
	// from the cache: its limit count and merge must see its own writes.
	direct, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("build receiver client: %w", err)
	}
	handler := &receiver.Receiver{
		Client: direct, Namespace: opts.Namespace, Config: opts.Config, Now: opts.Now,
		Metrics: receiver.NewMetrics(opts.Registerer),
	}
	hook := &webhookServer{addr: opts.WebhookAddr, listener: opts.Listener, handler: handler}
	if err := mgr.Add(hook); err != nil {
		return nil, err
	}
	// Ready means the webhook can take deliveries.
	if opts.HealthAddr != "" {
		if err := errors.Join(mgr.AddHealthzCheck("healthz", healthz.Ping), mgr.AddReadyzCheck("webhook", hook.ready)); err != nil {
			return nil, err
		}
	}
	return mgr, nil
}

// setupInvestigation adds the investigation controller and, with an advisor
// configured, the advice controller; both read with the same sources and
// count in the same metrics. Kubernetes reads reach namespaces outside the
// manager's cache, so they use the API reader. With triage the investigation
// controller also reads the operator's own incident store, through the
// manager's client, and with triage.logs the container logs.
func setupInvestigation(mgr ctrl.Manager, opts Options) error {
	kubeSource := &kube.Source{Reader: mgr.GetAPIReader(), Now: opts.Now}
	sources := map[string]evidence.LiveSource{
		evidence.SourcePrometheus: prometheusSource(opts.Config),
		evidence.SourceKubernetes: kubeSource,
	}
	readLogs, err := logReader(opts.Config, mgr.GetConfig(), mgr.GetAPIReader())
	if err != nil {
		return err
	}
	metrics := investigate.NewMetrics(opts.Registerer)
	r := &investigate.Reconciler{
		Client:    mgr.GetClient(),
		Config:    opts.Config,
		Knowledge: opts.Knowledge,
		Sources:   sources,
		Timeline:  kubeSource.Timeline,
		Incidents: incidentStore(mgr.GetClient(), opts.Now),
		Logs:      readLogs,
		Now:       opts.Now,
		Metrics:   metrics,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	a := opts.Config.Advisor
	if a == nil {
		return nil
	}
	advice := &investigate.AdviceReconciler{
		Client:    mgr.GetClient(),
		Config:    opts.Config,
		Knowledge: opts.Knowledge,
		Sources:   sources,
		Advisor:   advisorClient(a),
		Budget:    a.Budget,
		Now:       opts.Now,
		Metrics:   metrics,
	}
	if err := advice.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up advice controller: %w", err)
	}
	return nil
}

// prometheusSource is the configured Prometheus, with the CA bundle its
// certificate may be signed by; without an evidence.prometheus block the
// source is disabled. The source holds a lock, so it is built once and
// passed by pointer.
func prometheusSource(cfg *config.Config) evidence.LiveSource {
	p := cfg.Prometheus
	if p == nil {
		return evidence.DisabledSource{Name: evidence.SourcePrometheus}
	}
	return &prom.Source{URL: p.URL, TokenFile: p.TokenFile, CAFile: p.CAFile}
}

// advisorClient is the client of the configured model, with its CA bundle
// and the reasoning level of each step; the agent's level only with the
// agent block.
func advisorClient(a *config.Advisor) *advisor.Client {
	c := &advisor.Client{
		URL: a.URL, Model: a.Model, TokenFile: a.TokenFile, CAFile: a.CAFile,
		Reasoning: advisor.Reasoning{Reads: a.Reasoning.Reads, Hypotheses: a.Reasoning.Hypotheses},
	}
	if a.Agent != nil {
		c.Reasoning.Agent = a.Agent.Reasoning
	}
	return c
}

// incidentStore returns, for one Incident, the source of the operator's own
// incident store. It lists Incidents in that Incident's namespace only,
// which the reader's cache covers.
func incidentStore(reader client.Reader, now func() time.Time) func(*v1alpha1.Incident) evidence.LiveSource {
	return func(inc *v1alpha1.Incident) evidence.LiveSource {
		return &incidents.Source{Reader: reader, Incident: inc, Now: now}
	}
}

// logReader returns what reads the log excerpts of a target, or nil without
// a triage.logs block: no client for pods/log is built then, and the chart
// grants no permission for it. pods finds the target's pods around the
// cache; the logs themselves need a clientset, because pods/log is not an
// object a controller-runtime client reads.
func logReader(cfg *config.Config, restCfg *rest.Config, pods client.Reader) (func(context.Context, evidence.Target) []logs.Excerpt, error) {
	if cfg.Triage == nil || cfg.Triage.Logs == nil {
		return nil, nil
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("build the client for container logs: %w", err)
	}
	src := &logs.Source{Pods: pods, Logs: logs.ClientTailer{Client: clientset}, TailLines: cfg.Triage.Logs.TailLines}
	return src.Excerpts, nil
}

// webhookServer serves the receiver. It runs on every replica, not only the
// leader, so a standby can take deliveries.
type webhookServer struct {
	addr     string
	listener net.Listener
	handler  http.Handler
	bound    atomic.Bool // set once the listener is bound
}

// ready is a readiness check that fails until the listener is bound.
func (s *webhookServer) ready(*http.Request) error {
	if !s.bound.Load() {
		return errors.New("webhook listener is not bound yet")
	}
	return nil
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (*webhookServer) NeedLeaderElection() bool { return false }

// Start serves until ctx ends, then drains in-flight requests.
func (s *webhookServer) Start(ctx context.Context) error {
	lis := s.listener
	if lis == nil {
		var err error
		if lis, err = net.Listen("tcp", s.addr); err != nil {
			return fmt.Errorf("listen for webhooks: %w", err)
		}
	}
	s.bound.Store(true)
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(lis) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down webhook server: %w", err)
	}
	return nil
}
