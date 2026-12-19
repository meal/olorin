// Command demo runs one role of the demo workload: the backend (a queue and a
// connection pool with metrics) or one of its clients. Two further roles work
// with a language model's answers for the advisor scenarios: advisor-capture
// records them and advisor-replay serves the recordings. slack-fake serves a
// strict fake of Slack's Web API. crasher stands in for a service that a bad
// rollout breaks: it runs until stopped, or, told that a setting is missing,
// fails at start-up.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/demo"
	"github.com/meal/olorin/internal/slack/fake"
)

const usage = `usage: demo backend [flags]
       demo worker|producer|reporting --backend <url> [flags]
       demo advisor-capture --url <url> --model <name> --scenarios <dir> --out <dir> [flags]
       demo advisor-replay --recordings <dir> [flags]
       demo slack-fake --token <token> --channel <id> [flags]
       demo crasher [flags]

roles:
  backend     serve the queue, the connection pool and /metrics
  worker      take messages, one pool connection each, and work on them
  producer    enqueue messages at a steady rate
  reporting   hold pool connections until stopped
  advisor-capture
              send the advisor scenarios to an OpenAI-compatible server and
              write each request and answer to --out
  advisor-replay
              serve the recorded answers as an OpenAI-compatible server
  slack-fake  serve a strict fake of Slack's chat.postMessage and chat.update,
              with GET /messages and POST /fail for tests
  crasher     run until stopped; with --fail, log a start-up that fails
              because that setting is not set, and exit with status 1

flags of backend:
  --listen <addr>        listen address (default :8080)
  --pool-size <n>        pool connections (default 20)

flags of worker:
  --backend <url>        backend base URL (default $DEMO_BACKEND)
  --id <name>            worker name (default $HOSTNAME)
  --work <duration>      time spent on each message (default 200ms)

flags of producer:
  --backend <url>        backend base URL (default $DEMO_BACKEND)
  --rate <n>             messages per second (default 20)

flags of reporting:
  --backend <url>        backend base URL (default $DEMO_BACKEND)
  --id <name>            connection holder (default $HOSTNAME)
  --connections <n>      pool connections to hold (default 19)

flags of advisor-capture:
  --url <url>            API base URL, e.g. http://host:11434/v1
  --model <name>         model name sent with each request
  --token-file <path>    file holding a bearer token (optional)
  --reasoning-reads <level>       reasoning_effort for choosing reads (optional)
  --reasoning-hypotheses <level>  reasoning_effort for hypotheses (optional)
  --reasoning-agent <level>       reasoning_effort for the calls of a scenario
                         with an agent block (optional)
  --agent-only           record only the scenarios with an agent block, and
                         so write no <scenario>.reads.json and
                         <scenario>.hypotheses.json: the way to add to a
                         directory of committed recordings
  --scenarios <dir>      directory of scenario files
  --out <dir>            directory to write <scenario>.<step>.json into

flags of advisor-replay:
  --listen <addr>        listen address (default :8080)
  --recordings <dir>     directory of recordings made by advisor-capture

flags of slack-fake:
  --listen <addr>        listen address (default :8080)
  --token <token>        the bot token the fake accepts
  --channel <id>         the only channel the fake posts to

flags of crasher:
  --fail <setting>       name of the setting to report as not set, e.g.
                         DATABASE_URL (default $DEMO_FAIL; empty: do not fail)
`

const shutdownTimeout = 5 * time.Second

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run executes one command line and returns the process exit code: 0 after
// SIGINT or SIGTERM stopped the role, 1 on a runtime error, 2 on a usage
// error.
func run(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return runContext(ctx, args, stderr)
}

func runContext(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	role := args[0]
	fs := flag.NewFlagSet(role, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors are reported below, with the usage text
	var (
		listen, backend, id string
		poolSize, conns     int
		work                time.Duration
		rate                float64
		capture             advisor.Client
		scenarios, out      string
		agentOnly           bool
		recordings          string
		token, channel      string
		fail                string
	)
	switch role {
	case "backend":
		fs.StringVar(&listen, "listen", ":8080", "")
		fs.IntVar(&poolSize, "pool-size", 20, "")
	case "worker":
		fs.StringVar(&backend, "backend", os.Getenv("DEMO_BACKEND"), "")
		fs.StringVar(&id, "id", os.Getenv("HOSTNAME"), "")
		fs.DurationVar(&work, "work", 200*time.Millisecond, "")
	case "producer":
		fs.StringVar(&backend, "backend", os.Getenv("DEMO_BACKEND"), "")
		fs.Float64Var(&rate, "rate", 20, "")
	case "reporting":
		fs.StringVar(&backend, "backend", os.Getenv("DEMO_BACKEND"), "")
		fs.StringVar(&id, "id", os.Getenv("HOSTNAME"), "")
		fs.IntVar(&conns, "connections", 19, "")
	case "advisor-capture":
		fs.StringVar(&capture.URL, "url", "", "")
		fs.StringVar(&capture.Model, "model", "", "")
		fs.StringVar(&capture.TokenFile, "token-file", "", "")
		fs.StringVar(&capture.Reasoning.Reads, "reasoning-reads", "", "")
		fs.StringVar(&capture.Reasoning.Hypotheses, "reasoning-hypotheses", "", "")
		fs.StringVar(&capture.Reasoning.Agent, "reasoning-agent", "", "")
		fs.BoolVar(&agentOnly, "agent-only", false, "")
		fs.StringVar(&scenarios, "scenarios", "", "")
		fs.StringVar(&out, "out", "", "")
	case "advisor-replay":
		fs.StringVar(&listen, "listen", ":8080", "")
		fs.StringVar(&recordings, "recordings", "", "")
	case "slack-fake":
		fs.StringVar(&listen, "listen", ":8080", "")
		fs.StringVar(&token, "token", "", "")
		fs.StringVar(&channel, "channel", "", "")
	case "crasher":
		fs.StringVar(&fail, "fail", os.Getenv("DEMO_FAIL"), "")
	default:
		return usageError(stderr, fmt.Sprintf("unknown command %q", role))
	}
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(stderr, err.Error())
	}
	if fs.NArg() > 0 {
		return usageError(stderr, fmt.Sprintf("unexpected argument %q", fs.Arg(0)))
	}
	if role == "advisor-capture" {
		return runCapture(ctx, &capture, scenarios, out, agentOnly, stderr)
	}
	if role == "advisor-replay" {
		return runReplay(ctx, listen, recordings, stderr)
	}
	if role == "slack-fake" {
		return runSlackFake(ctx, listen, token, channel, stderr)
	}
	if role == "crasher" {
		return runCrasher(ctx, fail, stderr)
	}
	if role != "backend" {
		if u, err := url.Parse(backend); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return usageError(stderr, fmt.Sprintf("--backend (or $DEMO_BACKEND) must be an http(s) URL, got %q", backend))
		}
	}

	var err error
	switch role {
	case "backend":
		if poolSize <= 0 {
			return usageError(stderr, "--pool-size must be positive")
		}
		err = serve(ctx, listen, demo.NewBackend(demo.Options{PoolSize: poolSize}).Handler(),
			func(addr string) { slog.Info("demo backend listening", "addr", addr) })
	case "worker":
		if id == "" {
			return usageError(stderr, "--id (or $HOSTNAME) is required")
		}
		if work < 0 {
			return usageError(stderr, "--work must not be negative")
		}
		err = demo.RunWorker(ctx, demo.WorkerOptions{Backend: backend, ID: id, Work: work})
	case "producer":
		if rate <= 0 {
			return usageError(stderr, "--rate must be positive")
		}
		err = demo.RunProducer(ctx, demo.ProducerOptions{Backend: backend, Rate: rate})
	case "reporting":
		if conns <= 0 {
			return usageError(stderr, "--connections must be positive")
		}
		err = demo.RunReporting(ctx, demo.ReportingOptions{Backend: backend, Connections: conns, ID: id})
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demo: %v\n", err)
		return 1
	}
	return 0
}

// runCapture checks the advisor-capture flags and runs the capture: of every
// scenario, or with agentOnly of those with an agent block alone, which
// leaves the two-step recordings in out untouched. The server's address is
// never printed.
func runCapture(ctx context.Context, c *advisor.Client, scenarios, out string, agentOnly bool, stderr io.Writer) int {
	if err := config.CheckURL("--url", c.URL); err != nil {
		return usageError(stderr, err.Error())
	}
	if c.Model == "" {
		return usageError(stderr, "--model is required")
	}
	if err := config.CheckReasoning("--reasoning-reads", c.Reasoning.Reads); err != nil {
		return usageError(stderr, err.Error())
	}
	if err := config.CheckReasoning("--reasoning-hypotheses", c.Reasoning.Hypotheses); err != nil {
		return usageError(stderr, err.Error())
	}
	if err := config.CheckReasoning("--reasoning-agent", c.Reasoning.Agent); err != nil {
		return usageError(stderr, err.Error())
	}
	if scenarios == "" || out == "" {
		return usageError(stderr, "--scenarios and --out are required")
	}
	run := advisor.Capture
	if agentOnly {
		run = advisor.CaptureAgent
	}
	if err := run(ctx, c, scenarios, out, stderr); err != nil {
		_, _ = fmt.Fprintf(stderr, "demo: advisor-capture: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "demo: advisor-capture wrote its exchanges to %s\n", out)
	return 0
}

// runReplay serves the recordings in dir until ctx ends. The address it
// listens on is printed once the port is open.
func runReplay(ctx context.Context, listen, dir string, stderr io.Writer) int {
	if dir == "" {
		return usageError(stderr, "--recordings is required")
	}
	rec, err := advisor.LoadRecordings(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demo: advisor-replay: %v\n", err)
		return 1
	}
	err = serve(ctx, listen, advisor.NewReplay(rec), func(addr string) {
		_, _ = fmt.Fprintf(stderr, "demo: advisor-replay listening on %s with %d recordings\n", addr, len(rec))
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demo: advisor-replay: %v\n", err)
		return 1
	}
	return 0
}

// runSlackFake serves a fake of Slack for token and channel until ctx ends.
// The address it listens on is printed once the port is open; the token is
// never printed.
func runSlackFake(ctx context.Context, listen, token, channel string, stderr io.Writer) int {
	if token == "" || channel == "" {
		return usageError(stderr, "--token and --channel are required")
	}
	err := serve(ctx, listen, fake.New(token, channel), func(addr string) {
		_, _ = fmt.Fprintf(stderr, "demo: slack-fake listening on %s for channel %s\n", addr, channel)
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demo: slack-fake: %v\n", err)
		return 1
	}
	return 0
}

// runCrasher runs the crasher until ctx ends or, with fail naming a setting,
// until its start-up has failed. The role logs that failure itself, so
// nothing more is printed: a crash leaves the same lines every time. A fail
// that is not a setting's name is not printed either, as it may be a value.
func runCrasher(ctx context.Context, fail string, stderr io.Writer) int {
	if fail != "" && !demo.ValidSetting(fail) {
		return usageError(stderr, "--fail (or $DEMO_FAIL) must be the name of a setting in upper case, such as DATABASE_URL")
	}
	if err := demo.RunCrasher(ctx, demo.CrasherOptions{Fail: fail}); err != nil {
		return 1
	}
	return 0
}

func usageError(stderr io.Writer, msg string) int {
	_, _ = fmt.Fprintf(stderr, "demo: %s\n%s", msg, usage)
	return 2
}

// serve runs h on addr until ctx ends, then stops within shutdownTimeout.
// Requests blocked in the backend are released by ending ctx, which every
// request context derives from. announce is called with the bound address
// once the port is open.
func serve(ctx context.Context, addr string, h http.Handler, announce func(addr string)) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()
	announce(l.Addr().String())
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		_ = srv.Close()
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
