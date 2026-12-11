package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"

	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/playbook"
)

// runValidateCommand checks a knowledge directory the way the operator does
// at start-up, without a cluster, and prints what it loaded. Nothing reaches
// stdout unless the directory is valid.
func runValidateCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		knowledge  = fs.String("knowledge", os.Getenv("OLORIN_KNOWLEDGE"), "knowledge directory")
		configPath = fs.String("config", "", "operator configuration file")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n%s", fs.Arg(0), usage)
		return 2
	}
	report, err := validate(*knowledge, *configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	if _, err := io.WriteString(stdout, report); err != nil {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	return 0
}

// validate loads the knowledge in dir and, when configPath is set, checks it
// against that configuration. It returns the report of what was loaded.
//
// It is stricter than the operator in two places, where the operator would
// start and quietly investigate nothing: a directory without playbooks, and
// a playbook file the loader ignores because its name does not end in .yaml.
func validate(dir, configPath string) (string, error) {
	if dir == "" {
		return "", errors.New("--knowledge is required")
	}
	k, err := investigate.LoadKnowledge(dir)
	if err != nil {
		return "", err
	}
	playbooks := filepath.Join(dir, "playbooks")
	ignored, err := filepath.Glob(filepath.Join(playbooks, "*.yml"))
	if err != nil {
		return "", fmt.Errorf("list %s: %w", playbooks, err)
	}
	if len(ignored) > 0 {
		return "", fmt.Errorf("%s would be ignored: a playbook file name must end in .yaml", ignored[0])
	}
	if len(k.Playbooks) == 0 {
		return "", fmt.Errorf("no playbooks in %s: nothing would be investigated", playbooks)
	}

	var cfg *config.Config
	if configPath != "" {
		if cfg, err = config.Load(configPath); err != nil {
			return "", err
		}
		if err := investigate.CheckApplicable(k, cfg, logr.Discard()); err != nil {
			return "", err
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "knowledge %s is valid\n", dir)
	fmt.Fprintf(&b, "catalogue %s: %d queries\n", k.Catalog.Revision(), len(k.Catalog.Queries()))
	for _, pb := range k.Playbooks {
		act := pb.Action
		fmt.Fprintf(&b, "playbook %s version %d %s (%s)\n", pb.ID, pb.Version, pb.Revision, pb.Path)
		fmt.Fprintf(&b, "  match: alert %s, service %s\n", pb.Match.Alert, pb.Match.Service)
		fmt.Fprintf(&b, "  evidence: %d queries, %d conditions\n", len(pb.Evidence), len(pb.Conditions))
		fmt.Fprintf(&b, "  action: %s, %s %s from %d to %d\n", act.ID, act.Type, act.Target, act.From, act.To)
		if cfg != nil {
			fmt.Fprintf(&b, "  %s\n", applicability(pb, cfg))
		}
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
	return b.String(), nil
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
