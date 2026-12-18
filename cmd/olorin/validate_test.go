package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runValidate runs `olorin validate` with args and returns the exit code and
// both streams.
func runValidate(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("OLORIN_KNOWLEDGE", "")
	var out, errOut bytes.Buffer
	code = run(append([]string{"validate"}, args...), &out, &errOut)
	return code, out.String(), errOut.String()
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestValidateReportsWhatWasLoaded(t *testing.T) {
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir)
	if code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s", code, stderr)
	}
	for _, want := range []string{
		"queries",
		"playbook test.worker-capacity version 1",
		"test.worker-capacity.yaml",
		"alert OldestMessageAgeHigh, service demo-worker",
		"SetDeploymentReplicas staging-demo/demo-worker from 2 to 3",
		"not checked against a configuration",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, stdout)
		}
	}
}

func TestValidateWithConfigNamesTheSourcesAPlaybookAppliesTo(t *testing.T) {
	valid := filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml")
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", valid)
	if code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s", code, stderr)
	}
	if want := "applies to incidents from: grafana-staging"; !strings.Contains(stdout, want) {
		t.Errorf("stdout does not contain %q:\n%s", want, stdout)
	}
	if strings.Contains(stdout, "not checked against a configuration") {
		t.Errorf("stdout says the configuration was not checked:\n%s", stdout)
	}
}

// A playbook for a service no source configures loads, and would never be
// applied with this configuration: the report must say so.
func TestValidateSaysWhenNoSourceConfiguresTheService(t *testing.T) {
	dir := knowledgeCopy(t, func(dir string) {
		path := filepath.Join(dir, "playbooks", "test.worker-capacity.yaml")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, strings.Replace(string(b), "service: demo-worker", "service: billing", 1))
	})
	valid := filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml")
	code, stdout, stderr := runValidate(t, "--knowledge", dir, "--config", valid)
	if code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s", code, stderr)
	}
	if want := `applies to no incident: no source configures service "billing"`; !strings.Contains(stdout, want) {
		t.Errorf("stdout does not contain %q:\n%s", want, stdout)
	}
}

// Without a Prometheus address the operator starts and every Prometheus
// read fails: the report must say so, and must not when there is one.
func TestValidateSaysWhenNoPrometheusIsConfigured(t *testing.T) {
	testdata := filepath.Join("..", "..", "internal", "config", "testdata")
	const want = "no evidence.prometheus address"
	_, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", filepath.Join(testdata, "no-evidence.yaml"))
	if !strings.Contains(stdout, want) {
		t.Errorf("stdout does not contain %q:\n%s%s", want, stdout, stderr)
	}
	_, stdout, _ = runValidate(t, "--knowledge", knowledgeDir, "--config", filepath.Join(testdata, "valid.yaml"))
	if strings.Contains(stdout, want) {
		t.Errorf("stdout reports a missing Prometheus address for a configuration that has one:\n%s", stdout)
	}
}

func TestValidateRefuses(t *testing.T) {
	valid := filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml")
	playbook := filepath.Join("playbooks", "test.worker-capacity.yaml")
	edit := func(name, old, new string) func(dir string) {
		return func(dir string) {
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), old) {
				t.Fatalf("test setup: %s does not contain %q", name, old)
			}
			write(t, filepath.Join(dir, name), strings.Replace(string(b), old, new, 1))
		}
	}
	tests := []struct {
		name   string
		change func(dir string)
		config string
		want   string
	}{
		{"a misspelled key", edit(playbook, "requiresApproval:", "requireApproval:"), "", "requireApproval"},
		{"a query that is not in the catalogue", edit(playbook, "- worker.busy_ratio", "- worker.busy"), "", `"worker.busy"`},
		{"a number in a printed text", edit(playbook, "hypothesis: ", "hypothesis: Above 50 percent. "), "", "which a brief may only print as a measurement"},
		{"a playbook file ending in .yml", func(dir string) {
			write(t, filepath.Join(dir, "playbooks", "other.yml"), "id: other\n")
		}, "", "other.yml"},
		{"a catalogue named queries.yml", func(dir string) {
			if err := os.Rename(filepath.Join(dir, "queries.yaml"), filepath.Join(dir, "queries.yml")); err != nil {
				t.Fatal(err)
			}
		}, "", "queries.yaml"},
		{"a directory without playbooks", func(dir string) {
			if err := os.Remove(filepath.Join(dir, playbook)); err != nil {
				t.Fatal(err)
			}
		}, "", "no playbooks"},
		{"a target the configuration does not name", edit(playbook, "target: staging-demo/demo-worker", "target: production/demo-worker"), valid, "can never be applied"},
		{"a configuration that does not load", func(string) {}, filepath.Join("..", "..", "internal", "config", "testdata", "bad-retention.yaml"), "retention"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"--knowledge", knowledgeCopy(t, tt.change)}
			if tt.config != "" {
				args = append(args, "--config", tt.config)
			}
			code, stdout, stderr := runValidate(t, args...)
			if code != 1 {
				t.Errorf("exit code %d, want 1", code)
			}
			if !strings.Contains(stderr, tt.want) {
				t.Errorf("stderr does not contain %q:\n%s", tt.want, stderr)
			}
			if stdout != "" {
				t.Errorf("a refused directory printed a report:\n%s", stdout)
			}
		})
	}
}

func TestValidateUsage(t *testing.T) {
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"no knowledge", nil, 1, "--knowledge is required"},
		{"unknown flag", []string{"--nope"}, 2, "flag provided but not defined"},
		{"stray argument", []string{"extra"}, 2, `unexpected argument "extra"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := runValidate(t, tt.args...)
			if code != tt.code {
				t.Errorf("exit code %d, want %d", code, tt.code)
			}
			if !strings.Contains(stderr, tt.want) {
				t.Errorf("stderr does not contain %q:\n%s", tt.want, stderr)
			}
		})
	}
	var out bytes.Buffer
	run(nil, &bytes.Buffer{}, &out)
	if want := "olorin validate --knowledge <dir>"; !strings.Contains(out.String(), want) {
		t.Errorf("usage does not contain %q", want)
	}
}

// The knowledge directory comes from the environment when no flag names it,
// as for the other commands.
func TestValidateReadsTheKnowledgeDirectoryFromTheEnvironment(t *testing.T) {
	t.Setenv("OLORIN_KNOWLEDGE", knowledgeDir)
	var out, errOut bytes.Buffer
	if code := run([]string{"validate"}, &out, &errOut); code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s", code, errOut.String())
	}
}

// triageConfig writes valid.yaml with a triage block; logs is appended to
// the block.
func triageConfig(t *testing.T, logs string) string {
	t.Helper()
	base, err := os.ReadFile(filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "triage.yaml")
	write(t, path, string(base)+"triage:\n  enabled: true\n"+logs)
	return path
}

// workloadCatalogue is the test knowledge with one more catalogue entry that
// reads the pods of the workload: a read the chart permits only with triage.
func workloadCatalogue(t *testing.T) string {
	t.Helper()
	return knowledgeCopy(t, func(dir string) {
		path := filepath.Join(dir, "queries.yaml")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, string(b)+`  - id: worker.restarts
    unit: restarts
    aggregate: last
    description: Container restarts of the worker
    source: kubernetes
    read: pods.restarts
`)
	})
}

// With triage enabled the report lists the built-in reads, in the order
// their records are numbered, so that an operator sees what every
// investigation reads besides the playbook's evidence.
func TestValidateListsTheTriageReads(t *testing.T) {
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", triageConfig(t, ""))
	if code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s", code, stderr)
	}
	want := `triage: 13 built-in reads of every investigated workload
  T1 triage.replicas_desired: kubernetes deployment.desiredReplicas, replicas
  T2 triage.replicas_ready: kubernetes deployment.readyReplicas, replicas
  T3 triage.pods_restarts: kubernetes pods.restarts, restarts
  T4 triage.pods_waiting: kubernetes pods.waitingByReason, table of pods
  T5 triage.pods_terminated: kubernetes pods.terminatedByReason, table of pods
  T6 triage.pods_unschedulable: kubernetes pods.unschedulable, pods
  T7 triage.rollout_age: kubernetes rollout.ageSeconds, s
  T8 triage.rollout_revisions: kubernetes rollout.revisionsInWindow, revisions
  T9 triage.hpa_desired: kubernetes hpa.desiredReplicas, replicas
  T10 triage.hpa_max: kubernetes hpa.maxReplicas, replicas
  T11 triage.events: kubernetes events.byReason, table of events
  T12 triage.earlier_episodes: olorin incidents.earlierEpisodes, episodes
  T13 triage.firing_elsewhere: olorin incidents.firingElsewhere, incidents
  log excerpts: not read (triage.logs is not enabled)
`
	if !strings.Contains(stdout, want) {
		t.Errorf("stdout does not list the triage reads:\n%s\nwant in it:\n%s", stdout, want)
	}

	_, stdout, stderr = runValidate(t, "--knowledge", knowledgeDir, "--config", triageConfig(t, "  logs:\n    enabled: true\n    tailLines: 500\n"))
	if want := "  log excerpts: the last 500 lines of at most two containers, when the workload shows trouble\n"; !strings.Contains(stdout, want) {
		t.Errorf("stdout does not say how logs are read:\n%s%s", stdout, stderr)
	}
}

// Without triage, and without a configuration, the report is what it was
// before triage existed.
func TestValidateSaysNothingAboutTriageWhenItIsOff(t *testing.T) {
	valid := filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml")
	for _, args := range [][]string{{"--knowledge", knowledgeDir}, {"--knowledge", knowledgeDir, "--config", valid}} {
		code, stdout, stderr := runValidate(t, args...)
		if code != 0 {
			t.Fatalf("%v: exit code %d, stderr:\n%s", args, code, stderr)
		}
		if strings.Contains(stdout, "triage") || strings.Contains(stdout, "log excerpts") {
			t.Errorf("%v: stdout mentions triage:\n%s", args, stdout)
		}
	}
}

// A catalogue entry that reads pods needs permissions the chart grants only
// with triage: the operator refuses to start, and so does validate.
func TestValidateRefusesAWorkloadReadWithoutTriage(t *testing.T) {
	dir := workloadCatalogue(t)
	valid := filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml")
	code, stdout, stderr := runValidate(t, "--knowledge", dir, "--config", valid)
	if code != 1 || stdout != "" {
		t.Errorf("exit code %d, stdout:\n%s", code, stdout)
	}
	for _, want := range []string{"worker.restarts", "triage.enabled"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not contain %q:\n%s", want, stderr)
		}
	}

	// With triage it is a catalogue like any other.
	code, stdout, stderr = runValidate(t, "--knowledge", dir, "--config", triageConfig(t, ""))
	if code != 0 || !strings.Contains(stdout, "is valid") {
		t.Errorf("with triage: exit code %d, stderr:\n%s", code, stderr)
	}
	// Without a configuration nothing says whether triage is on.
	code, stdout, stderr = runValidate(t, "--knowledge", dir)
	if code != 0 || !strings.Contains(stdout, "not checked against a configuration") {
		t.Errorf("without a configuration: exit code %d, stderr:\n%s", code, stderr)
	}
}
