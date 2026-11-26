// Package replay runs the investigation pipeline over a recorded incident:
// alert, timeline and measurements in, rendered brief out. It needs no
// cluster, no network and no model.
package replay

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
	"github.com/meal/olorin/internal/yamlfile"
)

// LookBack is how far before the alert's start the evidence window opens.
const LookBack = 15 * time.Minute

// Config says where recorded incidents and the knowledge snapshot live.
type Config struct {
	IncidentsDir string // one sub-directory per scenario
	KnowledgeDir string // queries.yaml and playbooks/
}

// DefaultConfig points at the public demo, relative to the repository root.
func DefaultConfig() Config {
	return Config{IncidentsDir: "testdata/incidents", KnowledgeDir: "examples/demo/knowledge"}
}

// Scenarios lists the recorded incidents, sorted by name.
func Scenarios(cfg Config) ([]string, error) {
	entries, err := os.ReadDir(cfg.IncidentsDir)
	if err != nil {
		return nil, fmt.Errorf("list scenarios in %s: %w", cfg.IncidentsDir, err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// Run replays one scenario and returns its rendered brief. The evaluation
// time is the alert's receivedAt; nothing recorded after it is used. Only
// alert.yaml, timeline.yaml and measurements.yaml are read from the scenario.
func Run(cfg Config, scenario string) (string, error) {
	names, err := Scenarios(cfg)
	if err != nil {
		return "", err
	}
	known := false
	for _, n := range names {
		known = known || n == scenario
	}
	if !known {
		return "", fmt.Errorf("unknown scenario %q in %s; available: %s", scenario, cfg.IncidentsDir, strings.Join(names, ", "))
	}
	dir := filepath.Join(cfg.IncidentsDir, scenario)

	alert, err := loadAlert(filepath.Join(dir, "alert.yaml"))
	if err != nil {
		return "", err
	}
	timeline, err := loadTimeline(filepath.Join(dir, "timeline.yaml"))
	if err != nil {
		return "", err
	}
	cat, err := evidence.LoadCatalog(filepath.Join(cfg.KnowledgeDir, "queries.yaml"))
	if err != nil {
		return "", err
	}
	playbooks, err := playbook.LoadDir(filepath.Join(cfg.KnowledgeDir, "playbooks"), cat)
	if err != nil {
		return "", err
	}
	measurements := filepath.Join(dir, "measurements.yaml")
	src, err := evidence.NewFixtureSource(measurements, filepath.ToSlash(measurements), cat)
	if err != nil {
		return "", err
	}

	pb, err := playbook.Match(playbooks, alert.Alertname, alert.Service)
	if err != nil {
		return "", err
	}
	if pb == nil {
		return brief.Render(brief.Build(alert, timeline, nil, playbook.Decision{}, nil, cat))
	}
	pb.Path = filepath.ToSlash(pb.Path)
	ev, err := src.Collect(pb.Evidence, evidence.Window{Start: alert.StartsAt.Add(-LookBack), End: alert.ReceivedAt})
	if err != nil {
		return "", err
	}
	return brief.Render(brief.Build(alert, timeline, pb, playbook.Evaluate(pb, ev), ev, cat))
}

func loadAlert(path string) (brief.Alert, error) {
	var raw struct {
		Alertname   string `yaml:"alertname"`
		Service     string `yaml:"service"`
		Environment string `yaml:"environment"`
		Namespace   string `yaml:"namespace"`
		Fingerprint string `yaml:"fingerprint"`
		Status      string `yaml:"status"`
		StartsAt    string `yaml:"startsAt"`
		ReceivedAt  string `yaml:"receivedAt"`
	}
	if err := yamlfile.Load(path, &raw); err != nil {
		return brief.Alert{}, err
	}
	a := brief.Alert{
		Alertname: raw.Alertname, Service: raw.Service, Environment: raw.Environment,
		Namespace: raw.Namespace, Fingerprint: raw.Fingerprint, Status: raw.Status,
	}
	if a.Alertname == "" || a.Service == "" {
		return brief.Alert{}, fmt.Errorf("%s: alertname and service are required", path)
	}
	var err error
	if a.StartsAt, err = time.Parse(time.RFC3339, raw.StartsAt); err != nil {
		return brief.Alert{}, fmt.Errorf("%s: startsAt: %w", path, err)
	}
	if a.ReceivedAt, err = time.Parse(time.RFC3339, raw.ReceivedAt); err != nil {
		return brief.Alert{}, fmt.Errorf("%s: receivedAt: %w", path, err)
	}
	if a.ReceivedAt.Before(a.StartsAt) {
		return brief.Alert{}, fmt.Errorf("%s: receivedAt is before startsAt", path)
	}
	return a, nil
}

func loadTimeline(path string) ([]brief.Event, error) {
	var raw struct {
		Events []struct {
			T       string `yaml:"t"`
			Kind    string `yaml:"kind"`
			Object  string `yaml:"object"`
			Message string `yaml:"message"`
		} `yaml:"events"`
	}
	if err := yamlfile.Load(path, &raw); err != nil {
		return nil, err
	}
	out := make([]brief.Event, 0, len(raw.Events))
	for _, e := range raw.Events {
		t, err := time.Parse(time.RFC3339, e.T)
		if err != nil {
			return nil, fmt.Errorf("%s: event time: %w", path, err)
		}
		out = append(out, brief.Event{T: t, Kind: e.Kind, Object: e.Object, Message: e.Message})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].T.Before(out[j].T) })
	return out, nil
}
