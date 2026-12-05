package slack

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/investigate"
)

// leaderElectionID names the Lease that elects the Slack process; it is
// not the operator's, so the two elect independently.
const leaderElectionID = "olorin-slack"

// Refusals of the Slack process.
var (
	ErrNoSlackConfig = errors.New("slack requires a slack block in the configuration")
	ErrNoKnowledge   = errors.New("slack requires --knowledge")
)

// Options configure NewManager.
type Options struct {
	Namespace   string
	Config      *config.Config // its Slack block is required
	Knowledge   *investigate.Knowledge
	MetricsAddr string // default ":8081"; "0" disables
	HealthAddr  string // "" disables
	LeaderElect bool

	// Registerer receives the delivery metrics; nil → controller-runtime's
	// registry, which the metrics endpoint serves. A process that builds
	// several managers (tests) passes a registry of its own.
	Registerer prometheus.Registerer
	// SkipNameValidation lets several managers in one process register the
	// controller under the same name. For tests only.
	SkipNameValidation bool
}

// NewManager builds a manager that runs the delivery controller,
// leader-elected, over the Incidents of one namespace.
func NewManager(restCfg *rest.Config, opts Options) (ctrl.Manager, error) {
	if opts.Config == nil || opts.Config.Slack == nil {
		return nil, ErrNoSlackConfig
	}
	if opts.Knowledge == nil {
		return nil, ErrNoKnowledge
	}
	if opts.Namespace == "" {
		return nil, errors.New("namespace is required")
	}
	if opts.MetricsAddr == "" {
		opts.MetricsAddr = ":8081"
	}
	if opts.Registerer == nil {
		opts.Registerer = metrics.Registry
	}

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return nil, err
	}
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: opts.MetricsAddr},
		HealthProbeBindAddress: opts.HealthAddr,
		// The controller watches only Incidents, and only in this namespace.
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

	sl := opts.Config.Slack
	r := &Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Config:    opts.Config,
		Knowledge: opts.Knowledge,
		Slack: &Client{
			APIURL: sl.APIURL, TokenFile: sl.TokenFile,
			HTTP: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		},
		Metrics: NewMetrics(opts.Registerer),
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("set up delivery controller: %w", err)
	}
	if opts.HealthAddr != "" {
		if err := errors.Join(mgr.AddHealthzCheck("healthz", healthz.Ping), mgr.AddReadyzCheck("readyz", healthz.Ping)); err != nil {
			return nil, err
		}
	}
	return mgr, nil
}
