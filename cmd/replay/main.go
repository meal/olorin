// Command replay prints the incident brief for recorded scenarios.
//
//	replay [-incidents dir] [-knowledge dir] [scenario ...]
//
// Without a scenario argument it replays every scenario in name order.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/meal/olorin/internal/replay"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command and returns its exit code. Output is written only
// when every requested scenario succeeded.
func run(args []string, stdout, stderr io.Writer) int {
	cfg := replay.DefaultConfig()
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.IncidentsDir, "incidents", cfg.IncidentsDir, "directory with one sub-directory per scenario")
	fs.StringVar(&cfg.KnowledgeDir, "knowledge", cfg.KnowledgeDir, "directory with queries.yaml and playbooks/")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	scenarios := fs.Args()
	if len(scenarios) == 0 {
		all, err := replay.Scenarios(cfg)
		if err != nil {
			return fail(stderr, err)
		}
		if len(all) == 0 {
			return fail(stderr, fmt.Errorf("no scenarios in %s", cfg.IncidentsDir))
		}
		scenarios = all
	}

	var parts []string
	for _, s := range scenarios {
		out, err := replay.Run(cfg, s)
		if err != nil {
			return fail(stderr, err)
		}
		parts = append(parts, fmt.Sprintf("=== %s ===\n%s", s, out))
	}
	if _, err := fmt.Fprint(stdout, strings.Join(parts, "\n")); err != nil {
		return fail(stderr, err)
	}
	return 0
}

// fail reports err and returns the failure exit code. Nothing more can be
// done if stderr itself cannot be written.
func fail(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintln(stderr, "replay:", err)
	return 1
}
