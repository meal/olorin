package investigate

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

// capture returns a logger that appends each line to lines.
func capture(lines *[]string) logr.Logger {
	return funcr.New(func(_, args string) { *lines = append(*lines, args) }, funcr.Options{})
}

func book(id, alert, service, target string) *playbook.Playbook {
	return &playbook.Playbook{
		ID: id, Path: "playbooks/" + id + ".yaml",
		Match:  playbook.MatchKeys{Alert: alert, Service: service},
		Action: playbook.Action{ID: id + ".act", Target: target},
	}
}

func sources(services ...[]config.Service) *config.Config {
	cfg := &config.Config{}
	for i, s := range services {
		cfg.Sources = append(cfg.Sources, config.Source{Name: []string{"grafana-staging", "grafana-prod"}[i], Services: s})
	}
	return cfg
}

func svc(name, namespace, deployment string) config.Service {
	return config.Service{Name: name, Namespace: namespace, Deployment: deployment}
}

// TestCheckApplicable: what start-up can know from knowledge and
// configuration alone is decided at start-up.
func TestCheckApplicable(t *testing.T) {
	staging := []config.Service{svc("demo-worker", "staging-demo", "demo-worker")}
	tests := []struct {
		name  string
		pbs   []*playbook.Playbook
		cfg   *config.Config
		err   []string // substrings of the error; nil → no error
		lines [][]string
	}{
		{
			name: "(a) two playbooks match the same alert and service",
			pbs: []*playbook.Playbook{
				book("one", "QueueAgeHigh", "demo-worker", "staging-demo/demo-worker"),
				book("other", "QueueAgeHigh", "demo-worker", "staging-demo/demo-worker"),
			},
			cfg: sources(staging),
			err: []string{"playbooks/one.yaml", `"one"`, `"other"`, "QueueAgeHigh", "demo-worker"},
		},
		{
			name: "(b) the action target is the target of no configured service of that name",
			pbs:  []*playbook.Playbook{book("one", "QueueAgeHigh", "demo-worker", "prod/demo-worker")},
			cfg:  sources(staging, []config.Service{svc("demo-worker", "staging-demo", "demo-worker")}),
			err:  []string{"playbooks/one.yaml", `"one"`, "prod/demo-worker", "staging-demo/demo-worker", "never"},
		},
		{
			name: "(c) the target matches one source's service but not another's: logged, allowed",
			pbs:  []*playbook.Playbook{book("one", "QueueAgeHigh", "demo-worker", "staging-demo/demo-worker")},
			cfg:  sources(staging, []config.Service{svc("demo-worker", "prod", "demo-worker")}),
			lines: [][]string{
				{`"playbook"="one"`, `"source"="grafana-prod"`, `"actionTarget"="staging-demo/demo-worker"`, `"configuredTarget"="prod/demo-worker"`},
				{"playbooks loaded", `"playbooks"=1`},
			},
		},
		{
			name:  "(d) no source configures the playbook's service",
			pbs:   []*playbook.Playbook{book("one", "QueueAgeHigh", "billing", "billing/api")},
			cfg:   sources(staging),
			lines: [][]string{{"playbooks loaded", `"playbooks"=1`}},
		},
		{
			name:  "(e) no playbooks",
			cfg:   sources(staging),
			lines: [][]string{{"playbooks loaded", `"playbooks"=0`}},
		},
		{
			name: "different alerts or services are not ambiguous",
			pbs: []*playbook.Playbook{
				book("one", "QueueAgeHigh", "demo-worker", "staging-demo/demo-worker"),
				book("two", "QueueAgeLow", "demo-worker", "staging-demo/demo-worker"),
				book("three", "QueueAgeHigh", "billing", "billing/api"),
			},
			cfg:   sources(staging),
			lines: [][]string{{"playbooks loaded", `"playbooks"=3`}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lines []string
			err := CheckApplicable(&Knowledge{Playbooks: tt.pbs}, tt.cfg, capture(&lines))
			if tt.err == nil {
				if err != nil {
					t.Fatalf("CheckApplicable = %v, want no error", err)
				}
			} else {
				if err == nil {
					t.Fatal("CheckApplicable accepted the knowledge")
				}
				for _, want := range tt.err {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q lacks %q", err, want)
					}
				}
				return
			}
			if len(lines) != len(tt.lines) {
				t.Errorf("logged %d lines, want %d: %q", len(lines), len(tt.lines), lines)
			}
			for _, want := range tt.lines {
				found := false
				for _, line := range lines {
					all := true
					for _, part := range want {
						all = all && strings.Contains(line, part)
					}
					found = found || all
				}
				if !found {
					t.Errorf("no line with %q in %q", want, lines)
				}
			}
		})
	}
}

// TestCheckApplicableTestKnowledge: the test knowledge and the test
// configuration start.
func TestCheckApplicableTestKnowledge(t *testing.T) {
	var lines []string
	if err := CheckApplicable(knowledge(t), newHarnessConfig(), capture(&lines)); err != nil {
		t.Fatal(err)
	}
}

// TestCheckApplicableWorkloadReadsNeedTriage: a catalogue that reads pods,
// rollouts or autoscalers starts only with triage, which brings the
// permissions for those reads; the error names the first such query and the
// switch.
func TestCheckApplicableWorkloadReadsNeedTriage(t *testing.T) {
	load := func(file string) *Knowledge {
		t.Helper()
		c, err := evidence.LoadCatalog(filepath.Join("..", "evidence", "testdata", file+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return &Knowledge{Catalog: c}
	}
	staging := []config.Service{svc("demo-worker", "staging-demo", "demo-worker")}
	withTriage := sources(staging)
	withTriage.Triage = &config.Triage{}

	err := CheckApplicable(load("live-workload"), sources(staging), logr.Discard())
	if err == nil {
		t.Fatal("CheckApplicable accepted workload reads without triage")
	}
	for _, want := range []string{`"worker.restarts"`, evidence.ReadPodsRestarts, "triage.enabled"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "worker.waiting") {
		t.Errorf("error %q names more than the first query", err)
	}
	if err := CheckApplicable(load("live-workload"), withTriage, logr.Discard()); err != nil {
		t.Errorf("with triage: %v", err)
	}
	// Deployment reads and the event table need nothing triage brings.
	if err := CheckApplicable(load("live-valid"), sources(staging), logr.Discard()); err != nil {
		t.Errorf("a catalogue without workload reads: %v", err)
	}
}
