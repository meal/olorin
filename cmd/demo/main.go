// Command demo runs one role of the demo workload: the backend (a queue and a
// connection pool with metrics) or one of its clients. A further role,
// advisor-capture, records a model's answers for the advisor scenarios.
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
	"regexp"
	"syscall"
	"time"

	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/demo"
)

const usage = `usage: demo backend [flags]
       demo worker|producer|reporting --backend <url> [flags]
       demo advisor-capture --url <url> --model <name> --scenarios <dir> --out <dir> [flags]

roles:
  backend     serve the queue, the connection pool and /metrics
  worker      take messages, one pool connection each, and work on them
  producer    enqueue messages at a steady rate
  reporting   hold pool connections until stopped
  advisor-capture
              send the advisor scenarios to an OpenAI-compatible server and
              write each request and answer to --out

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
  --scenarios <dir>      directory of scenario files
  --out <dir>            directory to write <scenario>.<step>.json into
`

// reasoningLevel matches a reasoning_effort value such as low or medium.
var reasoningLevel = regexp.MustCompile(`^[a-z]+$`)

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
		fs.StringVar(&scenarios, "scenarios", "", "")
		fs.StringVar(&out, "out", "", "")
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
		return runCapture(ctx, &capture, scenarios, out, stderr)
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
		err = serve(ctx, listen, demo.NewBackend(demo.Options{PoolSize: poolSize}).Handler())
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

// runCapture checks the advisor-capture flags and runs the capture. The
// server's address is never printed.
func runCapture(ctx context.Context, c *advisor.Client, scenarios, out string, stderr io.Writer) int {
	if u, err := url.Parse(c.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return usageError(stderr, "--url must be an http(s) URL without user info, query or fragment")
	}
	if c.Model == "" {
		return usageError(stderr, "--model is required")
	}
	for name, v := range map[string]string{"--reasoning-reads": c.Reasoning.Reads, "--reasoning-hypotheses": c.Reasoning.Hypotheses} {
		if v != "" && !reasoningLevel.MatchString(v) {
			return usageError(stderr, name+" must be lower-case letters, such as low or medium")
		}
	}
	if scenarios == "" || out == "" {
		return usageError(stderr, "--scenarios and --out are required")
	}
	if err := advisor.Capture(ctx, c, scenarios, out); err != nil {
		_, _ = fmt.Fprintf(stderr, "demo: advisor-capture: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "demo: advisor-capture wrote its exchanges to %s\n", out)
	return 0
}

func usageError(stderr io.Writer, msg string) int {
	_, _ = fmt.Fprintf(stderr, "demo: %s\n%s", msg, usage)
	return 2
}

// serve runs h on addr until ctx ends, then stops within shutdownTimeout.
// Requests blocked in the backend are released by ending ctx, which every
// request context derives from.
func serve(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("demo backend listening", "addr", addr)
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
