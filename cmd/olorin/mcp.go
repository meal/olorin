package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/go-logr/logr"

	"github.com/meal/olorin/internal/mcp"
)

// runMCP serves the Incidents of one namespace to an MCP client on stdin
// and stdout until the client closes stdin or a signal arrives. It reads
// with the caller's kubeconfig and writes nothing to the cluster.
//
// stdout belongs to the protocol: every other word, the reason a tool call
// failed included, goes to stderr. So a store that cannot be opened is
// refused before the first byte is written.
func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	store := storeFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n%s", fs.Arg(0), usage)
		return 2
	}
	s, err := store.open()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	// Not controller-runtime's handler: that one may be set up once per
	// process and exits it on a second signal.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The server logs what it does not tell the client: the text of a failed
	// read, which may name the API server.
	ctx = logr.NewContext(ctx, logr.FromSlogHandler(slog.NewJSONHandler(stderr, nil)))
	if err := mcp.Serve(ctx, s, buildVersion(), stdin, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	return 0
}

// buildVersion is the module version this binary was built from, as the
// MCP client is told it; "dev" for a build from a working tree.
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
