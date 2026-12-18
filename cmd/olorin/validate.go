package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/meal/olorin/internal/collect/prom"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/playbook"
	"github.com/meal/olorin/internal/triage"
)

// runValidateCommand checks a knowledge directory the way the operator does
// at start-up, without a cluster, and prints what it loaded. Nothing reaches
// stdout unless the directory is valid. With --prometheus it also reads the
// playbooks' queries from that Prometheus; the report is then printed whenever
// Prometheus answered, also when some query cannot be evidence.
func runValidateCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		knowledge  = fs.String("knowledge", os.Getenv("OLORIN_KNOWLEDGE"), "knowledge directory")
		configPath = fs.String("config", "", "operator configuration file")
		promURL    = fs.String("prometheus", "", "Prometheus address to read the playbooks' queries from")
		promToken  = fs.String("prometheus-token-file", "", "bearer token for --prometheus")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n%s", fs.Arg(0), usage)
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	switch {
	case *promToken != "" && *promURL == "":
		return fail(errors.New("--prometheus-token-file needs --prometheus"))
	case *promURL != "" && *configPath == "":
		return fail(errors.New("--prometheus needs --config: the queries are read for the services the configuration names"))
	case *promURL != "":
		if err := config.CheckURL("--prometheus", *promURL); err != nil {
			return fail(err)
		}
		// The reader would report an unusable token file as an unreachable
		// Prometheus; say what is wrong before anything is sent.
		if *promToken != "" {
			b, err := os.ReadFile(*promToken)
			if err != nil {
				return fail(fmt.Errorf("--prometheus-token-file: %w", err))
			}
			if strings.TrimSpace(string(b)) == "" {
				return fail(fmt.Errorf("--prometheus-token-file: %s is empty", *promToken))
			}
		}
	}
	report, k, cfg, err := validate(*knowledge, *configPath)
	if err != nil {
		return fail(err)
	}
	var liveErr error
	if *promURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), liveDeadline)
		defer cancel()
		var live string
		live, liveErr = readLive(ctx, k, cfg, &prom.Source{URL: *promURL, TokenFile: *promToken}, time.Now())
		if live == "" {
			return fail(liveErr)
		}
		report += live
	}
	if _, err := io.WriteString(stdout, report); err != nil {
		return fail(err)
	}
	if liveErr != nil {
		return fail(liveErr)
	}
	return 0
}

// validate loads the knowledge in dir and, when configPath is set, checks it
// against that configuration. It returns the report of what was loaded, and
// the knowledge and the configuration (nil without configPath).
//
// It is stricter than the operator in two places, where the operator would
// start and quietly investigate nothing: a directory without playbooks, and
// a playbook file the loader ignores because its name does not end in .yaml.
func validate(dir, configPath string) (report string, k *investigate.Knowledge, cfg *config.Config, err error) {
	if dir == "" {
		return "", nil, nil, errors.New("--knowledge is required")
	}
	if k, err = investigate.LoadKnowledge(dir); err != nil {
		return "", nil, nil, err
	}
	playbooks := filepath.Join(dir, "playbooks")
	ignored, err := filepath.Glob(filepath.Join(playbooks, "*.yml"))
	if err != nil {
		return "", nil, nil, fmt.Errorf("list %s: %w", playbooks, err)
	}
	if len(ignored) > 0 {
		return "", nil, nil, fmt.Errorf("%s would be ignored: a playbook file name must end in .yaml", ignored[0])
	}
	if len(k.Playbooks) == 0 {
		return "", nil, nil, fmt.Errorf("no playbooks in %s: nothing would be investigated", playbooks)
	}

	if configPath != "" {
		if cfg, err = config.Load(configPath); err != nil {
			return "", nil, nil, err
		}
		if err := investigate.CheckApplicable(k, cfg, logr.Discard()); err != nil {
			return "", nil, nil, err
		}
		if err := checkWorkloadReads(k, cfg, dir); err != nil {
			return "", nil, nil, err
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "knowledge %s is valid\n", dir)
	fmt.Fprintf(&b, "catalogue %s: %s\n", k.Catalog.Revision(), count(len(k.Catalog.Queries()), "query", "queries"))
	for _, pb := range k.Playbooks {
		act := pb.Action
		fmt.Fprintf(&b, "playbook %s version %d %s (%s)\n", pb.ID, pb.Version, pb.Revision, pb.Path)
		fmt.Fprintf(&b, "  match: alert %s, service %s\n", pb.Match.Alert, pb.Match.Service)
		fmt.Fprintf(&b, "  evidence: %s, %s\n", count(len(pb.Evidence), "query", "queries"), count(len(pb.Conditions), "condition", "conditions"))
		fmt.Fprintf(&b, "  action: %s, %s %s from %d to %d\n", act.ID, act.Type, act.Target, act.From, act.To)
		if cfg != nil {
			fmt.Fprintf(&b, "  %s\n", applicability(pb, cfg))
		}
	}
	if cfg != nil && cfg.Triage != nil {
		b.WriteString(triageReads(cfg.Triage))
	}
	if cfg != nil && cfg.Prometheus == nil {
		for _, q := range k.Catalog.Queries() {
			if q.Source == evidence.SourcePrometheus {
				fmt.Fprintf(&b, "no evidence.prometheus address in %s: every Prometheus query would be recorded as source_disabled and no action proposed\n", configPath)
				break
			}
		}
	}
	if cfg == nil {
		b.WriteString("not checked against a configuration: pass --config to check that each playbook's service and action target are configured\n")
	}
	return b.String(), k, cfg, nil
}

// checkWorkloadReads refuses a catalogue that reads more of a workload than
// its Deployment while triage is off: the chart grants the permissions to
// list pods, ReplicaSets and autoscalers only with triage, so every such
// read would fail as forbidden. The operator refuses to start for the same
// reason.
func checkWorkloadReads(k *investigate.Knowledge, cfg *config.Config, dir string) error {
	if cfg.Triage != nil {
		return nil
	}
	qs := k.Catalog.WorkloadQueries()
	if len(qs) == 0 {
		return nil
	}
	return fmt.Errorf("%s: query %q reads %s, which the operator may read only with triage.enabled: true in its configuration",
		filepath.Join(dir, "queries.yaml"), qs[0].ID, qs[0].Read)
}

// triageReads lists what every investigation reads of its target workload
// besides the playbook's evidence, under the IDs the records get.
func triageReads(t *config.Triage) string {
	var b strings.Builder
	qs := triage.Queries()
	fmt.Fprintf(&b, "triage: %d built-in reads of every investigated workload\n", len(qs))
	for i, q := range qs {
		unit := q.Unit
		if q.IsTable() {
			unit = "table of " + unit
		}
		fmt.Fprintf(&b, "  %s %s: %s %s, %s\n", triage.ID(i), q.ID, q.Source, q.Read, unit)
	}
	if t.Logs == nil {
		b.WriteString("  log excerpts: not read (triage.logs is not enabled)\n")
	} else {
		fmt.Fprintf(&b, "  log excerpts: the last %d lines of at most two containers, when the workload shows trouble\n", t.Logs.TailLines)
	}
	return b.String()
}

// applicability says which sources' incidents pb is applied to. Start-up has
// already refused a playbook whose service is configured and whose target is
// no source's.
func applicability(pb *playbook.Playbook, cfg *config.Config) string {
	var applies, other []string
	for _, src := range cfg.Sources {
		svc, ok := src.Service(pb.Match.Service)
		if !ok {
			continue
		}
		if svc.Namespace+"/"+svc.Deployment == pb.Action.Target {
			applies = append(applies, src.Name)
		} else {
			other = append(other, src.Name)
		}
	}
	if len(applies) == 0 {
		return fmt.Sprintf("applies to no incident: no source configures service %q", pb.Match.Service)
	}
	line := "applies to incidents from: " + strings.Join(applies, ", ")
	if len(other) > 0 {
		line += " (not from " + strings.Join(other, ", ") + ": the service's configured target differs there)"
	}
	return line
}
