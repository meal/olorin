// Command olorin runs the Incident operator.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/operator"
	"github.com/meal/olorin/internal/slack"
)

const usage = `usage: olorin controller --config <file> [flags]
       olorin brief <incident> [flags]
       olorin report <incident> [flags]
       olorin ask <incident> <question…> --config <file> [flags]
       olorin reinvestigate <incident> [flags]
       olorin mcp [flags]
       olorin slack --config <file> --knowledge <dir> [flags]
       olorin validate --knowledge <dir> [--config <file> [--prometheus <url>]]

commands:
  controller     run the webhook receiver and the Incident controller
  brief          print the brief of an investigated Incident
  report         print a Markdown report of an Incident, as a starting point
                 for a review
  ask            put one question about an investigated Incident to the
                 configured model; the answer is not verified
  reinvestigate  ask the operator to investigate a firing Incident again
  mcp            serve the Incidents of a namespace to an MCP client over
                 stdin and stdout, read-only
  slack          post one Slack message per investigated incident and keep it
                 current
  validate       check a knowledge directory as the operator does at start-up,
                 without a cluster, and print what it holds

flags of controller:
  --config <file>        operator configuration (required)
  --namespace <name>     namespace to serve (default $POD_NAMESPACE)
  --webhook-addr <addr>  webhook listen address (default :8080)
  --metrics-addr <addr>  metrics listen address, "0" disables (default :8081)
  --health-addr <addr>   health probe listen address, "" disables (default :8082)
  --leader-elect         elect one active controller among replicas
  --knowledge <dir>      query catalogue and playbooks; enables investigations
                         (default $OLORIN_KNOWLEDGE; empty: no investigations;
                         required when the configuration has an advisor)

flags of brief and report:
  --namespace <name>     namespace of the Incident (default $POD_NAMESPACE)
  --knowledge <dir>      query catalogue and playbooks (default $OLORIN_KNOWLEDGE)
  --kubeconfig <file>    client configuration (default: in-cluster, else the
                         default kubeconfig)

flags of ask:
  --config <file>        operator configuration with an advisor block
                         (required): the model that is asked
  --namespace, --knowledge, --kubeconfig
                         as for brief
  A question with a word that starts with - must be quoted or follow --,
  after which nothing is a flag: olorin ask <incident> --config <file> --
  what does -h mean

flags of reinvestigate:
  --namespace <name>     namespace of the Incident (default $POD_NAMESPACE)
  --kubeconfig <file>    client configuration, as for brief

flags of mcp:
  --namespace <name>     namespace whose Incidents are served (default
                         $POD_NAMESPACE)
  --knowledge, --kubeconfig
                         as for brief; the caller needs get and list on
                         Incidents only

flags of slack:
  --config <file>        operator configuration with a slack block (required)
  --namespace <name>     namespace to serve (default $POD_NAMESPACE)
  --knowledge <dir>      query catalogue and playbooks (default
                         $OLORIN_KNOWLEDGE; required)
  --metrics-addr <addr>  metrics listen address, "0" disables (default :8081)
  --health-addr <addr>   health probe listen address, "" disables (default :8082)
  --leader-elect         elect one active process among replicas

flags of validate:
  --knowledge <dir>      query catalogue and playbooks (default
                         $OLORIN_KNOWLEDGE; required)
  --config <file>        operator configuration; also checks that each
                         playbook's service and action target are configured,
                         that a catalogue with workload reads has triage
                         enabled, and lists the triage reads when it is
  --prometheus <url>     also read each playbook's Prometheus queries from
                         this address, as an investigation starting now
                         would (needs --config)
  --prometheus-token-file <file>
                         bearer token for --prometheus
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes one command line, reading the process's standard input where
// a command reads one (only mcp does).
func run(args []string, stdout, stderr io.Writer) int {
	return runWith(args, os.Stdin, stdout, stderr)
}

// runWith executes one command line and returns the process exit code: 0 on
// a clean stop or printed output, 1 on a runtime or configuration error, 2
// on a usage error. Only what a command is asked for is written to stdout: a
// brief, a report, an answer, what a re-investigation request will do, a
// validation report, or the protocol messages of mcp.
func runWith(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "brief":
		return runBrief(args[1:], stdout, stderr)
	case "report":
		return runReport(args[1:], stdout, stderr)
	case "ask":
		return runAsk(args[1:], stdout, stderr)
	case "reinvestigate":
		return runReinvestigate(args[1:], stdout, stderr)
	case "mcp":
		return runMCP(args[1:], stdin, stdout, stderr)
	case "slack":
		return runSlackCommand(args[1:], stderr)
	case "validate":
		return runValidateCommand(args[1:], stdout, stderr)
	case "controller":
	default:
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

// runBrief prints the brief of one stored investigation. Nothing reaches
// stdout unless the whole brief rendered.
func runBrief(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("brief", flag.ContinueOnError)
	fs.SetOutput(stderr)
	store := storeFlags(fs)
	name, code := incidentName(fs, args, stderr)
	if code != 0 {
		return code
	}
	return printed(stdout, stderr, name, store, func(s *clusterStore) (string, error) {
		return s.Brief(context.Background(), name)
	})
}

// runReport prints the Markdown report of one Incident: of its stored
// investigation, or, when it has none, of what the alert itself said.
// Nothing reaches stdout unless the whole report rendered.
func runReport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	store := storeFlags(fs)
	name, code := incidentName(fs, args, stderr)
	if code != 0 {
		return code
	}
	return printed(stdout, stderr, name, store, func(s *clusterStore) (string, error) {
		return s.Report(context.Background(), name)
	})
}

// printed opens the store the flags name, renders with it and writes the
// result to stdout; a failure is one line on stderr and exit code 1.
func printed(stdout, stderr io.Writer, name string, flags storeOptions, render func(*clusterStore) (string, error)) int {
	s, err := flags.open()
	if err == nil {
		var out string
		if out, err = render(s); err == nil {
			_, _ = io.WriteString(stdout, out)
			return 0
		}
		err = s.worded(name, err)
	}
	_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
	return 1
}

// clientConfig is the file when one is named, else the in-cluster
// configuration, else the default kubeconfig loading rules.
func clientConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
}

// runController loads the configuration and the knowledge, checks that the
// knowledge can apply to the configuration, then runs the manager described
// by opts until a signal stops it.
func runController(configPath, knowledgeDir string, opts operator.Options) error {
	if configPath == "" {
		return errors.New("--config is required")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	opts.Config = cfg
	if cfg.Advisor != nil && knowledgeDir == "" {
		return errors.New("advisor requires --knowledge")
	}
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))
	if cfg.SlackErr != nil {
		// The operator never uses the block: a mistake in it must not stop
		// the operator, only the Slack process.
		ctrl.Log.WithName("config").Error(cfg.SlackErr, "the slack block is invalid; olorin slack will refuse to start until it is fixed")
	}
	if knowledgeDir != "" {
		if opts.Knowledge, err = investigate.LoadKnowledge(knowledgeDir); err != nil {
			return err
		}
		// Refused here, before any cluster is contacted.
		if err := investigate.CheckApplicable(opts.Knowledge, cfg, ctrl.Log.WithName("knowledge")); err != nil {
			return err
		}
	}
	if opts.Namespace == "" {
		return errors.New("namespace unknown: set --namespace or POD_NAMESPACE")
	}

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

// runSlackCommand parses the flags of slack and runs the Slack process.
func runSlackCommand(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("slack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		configPath  = fs.String("config", "", "operator configuration file")
		namespace   = fs.String("namespace", os.Getenv("POD_NAMESPACE"), "namespace to serve")
		metricsAddr = fs.String("metrics-addr", ":8081", "metrics listen address")
		healthAddr  = fs.String("health-addr", ":8082", "health probe listen address")
		leaderElect = fs.Bool("leader-elect", false, "elect one active process")
		knowledge   = fs.String("knowledge", os.Getenv("OLORIN_KNOWLEDGE"), "knowledge directory")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n%s", fs.Arg(0), usage)
		return 2
	}
	opts := slack.Options{
		Namespace: *namespace, MetricsAddr: *metricsAddr, HealthAddr: *healthAddr, LeaderElect: *leaderElect,
	}
	if err := runSlack(*configPath, *knowledge, opts); err != nil {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	return 0
}

// runSlack loads the configuration and the knowledge, refuses to start
// with an invalid slack block, without one or without knowledge, then runs
// the Slack process until a signal stops it. The token file is not opened
// here: it is read on every call to Slack.
func runSlack(configPath, knowledgeDir string, opts slack.Options) error {
	if configPath == "" {
		return errors.New("--config is required")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if cfg.SlackErr != nil {
		return cfg.SlackErr
	}
	if cfg.Slack == nil {
		return slack.ErrNoSlackConfig
	}
	if knowledgeDir == "" {
		return slack.ErrNoKnowledge
	}
	opts.Config = cfg
	if opts.Knowledge, err = investigate.LoadKnowledge(knowledgeDir); err != nil {
		return err
	}
	if opts.Namespace == "" {
		return errors.New("namespace unknown: set --namespace or POD_NAMESPACE")
	}
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load Kubernetes client configuration: %w", err)
	}
	mgr, err := slack.NewManager(restCfg, opts)
	if err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
