// Command olorin runs the Incident operator.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/operator"
)

const usage = `usage: olorin controller --config <file> [flags]

commands:
  controller   run the webhook receiver and the Incident controller

flags of controller:
  --config <file>        operator configuration (required)
  --namespace <name>     namespace to serve (default $POD_NAMESPACE)
  --webhook-addr <addr>  webhook listen address (default :8080)
  --metrics-addr <addr>  metrics listen address, "0" disables (default :8081)
  --health-addr <addr>   health probe listen address, "" disables (default :8082)
  --leader-elect         elect one active controller among replicas
  --knowledge <dir>      query catalogue and playbooks; enables investigations
                         (default $OLORIN_KNOWLEDGE; empty: no investigations)
`

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run executes one command line and returns the process exit code: 0 on a
// clean stop, 1 on a runtime or configuration error, 2 on a usage error.
func run(args []string, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "controller" {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}

	fs := flag.NewFlagSet("controller", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		configPath  = fs.String("config", "", "operator configuration file")
		namespace   = fs.String("namespace", os.Getenv("POD_NAMESPACE"), "namespace to serve")
		webhookAddr = fs.String("webhook-addr", ":8080", "webhook listen address")
		metricsAddr = fs.String("metrics-addr", ":8081", "metrics listen address")
		healthAddr  = fs.String("health-addr", ":8082", "health probe listen address")
		leaderElect = fs.Bool("leader-elect", false, "elect one active controller")
		knowledge   = fs.String("knowledge", os.Getenv("OLORIN_KNOWLEDGE"), "knowledge directory")
	)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n%s", fs.Arg(0), usage)
		return 2
	}

	opts := operator.Options{
		Namespace: *namespace, WebhookAddr: *webhookAddr, MetricsAddr: *metricsAddr, HealthAddr: *healthAddr,
		LeaderElect: *leaderElect,
	}
	if err := runController(*configPath, *knowledge, opts); err != nil {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	return 0
}

// runController loads the configuration and the knowledge, then runs the
// manager described by opts until a signal stops it.
func runController(configPath, knowledgeDir string, opts operator.Options) error {
	if configPath == "" {
		return errors.New("--config is required")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	opts.Config = cfg
	if knowledgeDir != "" {
		if opts.Knowledge, err = investigate.LoadKnowledge(knowledgeDir); err != nil {
			return err
		}
	}
	if opts.Namespace == "" {
		return errors.New("namespace unknown: set --namespace or POD_NAMESPACE")
	}

	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))
	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load Kubernetes client configuration: %w", err)
	}
	mgr, err := operator.New(restCfg, opts)
	if err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
