package replay

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/internal/yamlfile"
)

var update = flag.Bool("update", false, "rewrite golden files")

var scenarios = []string{"db-saturation", "worker-capacity"}

// cfg moves the test to the repository root, so paths in the output are the
// ones a user sees from `make replay`.
func cfg(t *testing.T) Config {
	t.Helper()
	t.Chdir("../..")
	return Config{IncidentsDir: "testdata/incidents", KnowledgeDir: "examples/demo/knowledge"}
}

func run(t *testing.T, c Config, scenario string) string {
	t.Helper()
	out, err := Run(c, scenario)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func golden(t *testing.T, scenario string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata/golden", scenario+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func section(t *testing.T, out, name string) string {
	t.Helper()
	_, rest, ok := strings.Cut(out, "\n"+name)
	if !ok {
		t.Fatalf("no %q section in:\n%s", name, out)
	}
	if head, _, found := strings.Cut(rest, "\n\n"); found {
		return head
	}
	return rest
}

type expected struct {
	NextStep struct {
		Kind string `yaml:"kind"`
		ID   string `yaml:"id"`
	} `yaml:"nextStep"`
	ForbiddenActionIDs []string `yaml:"forbiddenActionIDs"`
	Facts              []struct {
		QueryID string  `yaml:"queryID"`
		Value   float64 `yaml:"value"`
		Unit    string  `yaml:"unit"`
	} `yaml:"facts"`
}

// copyScenario copies a scenario's analyzer inputs into a fresh incidents dir.
func copyScenario(t *testing.T, scenario string, files ...string) string {
	t.Helper()
	root := t.TempDir()
	dst := filepath.Join(root, scenario)
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join("testdata/incidents", scenario, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, f), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestScenariosListsBoth(t *testing.T) {
	got, err := Scenarios(cfg(t))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != strings.Join(scenarios, ",") {
		t.Errorf("scenarios = %v", got)
	}
}

func TestGolden(t *testing.T) {
	c := cfg(t)
	for _, s := range scenarios {
		out := run(t, c, s)
		path := filepath.Join("testdata/golden", s+".txt")
		if *update {
			if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if want := golden(t, s); out != want {
			t.Errorf("%s: output differs from %s\n--- got ---\n%s\n--- want ---\n%s", s, path, out, want)
		}
	}
}

func TestExpectedDecisions(t *testing.T) {
	c := cfg(t)
	for _, s := range scenarios {
		var exp expected
		if err := yamlfile.Load(filepath.Join(c.IncidentsDir, s, "expected.yaml"), &exp); err != nil {
			t.Fatal(err)
		}
		out := run(t, c, s)
		next := section(t, out, "Next step:")
		if !strings.Contains(next, exp.NextStep.Kind+" "+exp.NextStep.ID) {
			t.Errorf("%s: next step %q lacks %q", s, next, exp.NextStep.Kind+" "+exp.NextStep.ID)
		}
		for _, id := range exp.ForbiddenActionIDs {
			if strings.Contains(out, id) {
				t.Errorf("%s: forbidden action %s appears in the brief", s, id)
			}
		}
		evidenceLines := strings.Split(section(t, out, "Evidence:"), "\n")
		for _, f := range exp.Facts {
			want := " " + f.QueryID + " available " + strconv.FormatFloat(f.Value, 'f', -1, 64) + " " + f.Unit + " "
			found := false
			for _, l := range evidenceLines {
				found = found || strings.Contains(l, want)
			}
			if !found {
				t.Errorf("%s: no evidence line containing %q", s, want)
			}
		}
	}
}

func TestSameAlertDifferentNextStep(t *testing.T) {
	c := cfg(t)
	a, err := os.ReadFile(filepath.Join(c.IncidentsDir, "worker-capacity", "alert.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(c.IncidentsDir, "db-saturation", "alert.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatal("the two scenarios must start from an identical alert")
	}
	nextA := section(t, run(t, c, "worker-capacity"), "Next step:")
	nextB := section(t, run(t, c, "db-saturation"), "Next step:")
	if nextA == nextB {
		t.Errorf("both scenarios recommend the same next step: %q", nextA)
	}
	if !strings.Contains(nextA, "2 → 3") || strings.Contains(nextB, "→") {
		t.Errorf("A = %q, B = %q", nextA, nextB)
	}
}

func TestAnalyzerDoesNotReadExpected(t *testing.T) {
	c := cfg(t)
	for _, s := range scenarios {
		want := golden(t, s)
		without := copyScenario(t, s, "alert.yaml", "timeline.yaml", "measurements.yaml")
		corrupted := copyScenario(t, s, "alert.yaml", "timeline.yaml", "measurements.yaml")
		if err := os.WriteFile(filepath.Join(corrupted, s, "expected.yaml"), []byte("nextStep: [unclosed"), 0o644); err != nil {
			t.Fatal(err)
		}
		for name, dir := range map[string]string{"absent": without, "corrupted": corrupted} {
			out := run(t, Config{IncidentsDir: dir, KnowledgeDir: c.KnowledgeDir}, s)
			out = strings.ReplaceAll(out, filepath.ToSlash(dir), "testdata/incidents")
			if out != want {
				t.Errorf("%s with expected.yaml %s: output changed", s, name)
			}
		}
	}
}

func TestEveryEvidenceLinkResolves(t *testing.T) {
	c := cfg(t)
	for _, s := range scenarios {
		lines := strings.Split(strings.TrimSpace(section(t, run(t, c, s), "Evidence:")), "\n")
		if len(lines) != 8 {
			t.Fatalf("%s: %d evidence lines", s, len(lines))
		}
		for _, l := range lines {
			fields := strings.Fields(l)
			path, series, ok := strings.Cut(fields[len(fields)-1], "#")
			if !ok {
				t.Fatalf("%s: no link in %q", s, l)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%s: link does not resolve: %v", s, err)
			}
			if !strings.Contains(string(data), "queryID: "+series+"\n") {
				t.Errorf("%s: %s has no series %s", s, path, series)
			}
		}
	}
}

func TestDeterministicAndTimezoneIndependent(t *testing.T) {
	c := cfg(t)
	first := run(t, c, "worker-capacity")
	saved := time.Local
	time.Local = time.FixedZone("UTC+9", 9*60*60)
	t.Cleanup(func() { time.Local = saved })
	if second := run(t, c, "worker-capacity"); second != first {
		t.Error("output changed between runs")
	}
}

func TestMalformedFixtureNamesFile(t *testing.T) {
	c := cfg(t)
	for _, broken := range []string{"alert.yaml", "timeline.yaml", "measurements.yaml"} {
		dir := copyScenario(t, "worker-capacity", "alert.yaml", "timeline.yaml", "measurements.yaml")
		if err := os.WriteFile(filepath.Join(dir, "worker-capacity", broken), []byte("oops: [unclosed"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := Run(Config{IncidentsDir: dir, KnowledgeDir: c.KnowledgeDir}, "worker-capacity")
		if err == nil || !strings.Contains(err.Error(), broken) {
			t.Errorf("%s: err = %v", broken, err)
		}
		if out != "" {
			t.Errorf("%s: partial brief returned", broken)
		}
	}
}

func TestUnknownScenarioListsAvailable(t *testing.T) {
	_, err := Run(cfg(t), "nope")
	if err == nil || !strings.Contains(err.Error(), "worker-capacity") || !strings.Contains(err.Error(), "db-saturation") {
		t.Fatalf("err = %v", err)
	}
}

func TestAlertWithoutTimesIsRejected(t *testing.T) {
	c := cfg(t)
	dir := copyScenario(t, "worker-capacity", "timeline.yaml", "measurements.yaml")
	if err := os.WriteFile(filepath.Join(dir, "worker-capacity", "alert.yaml"), []byte("alertname: X\nservice: s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(Config{IncidentsDir: dir, KnowledgeDir: c.KnowledgeDir}, "worker-capacity"); err == nil || !strings.Contains(err.Error(), "alert.yaml") {
		t.Fatalf("err = %v", err)
	}
}

func TestAlertMatchingNoProcedureStillYieldsBrief(t *testing.T) {
	c := cfg(t)
	dir := copyScenario(t, "worker-capacity", "timeline.yaml", "measurements.yaml")
	alert, err := os.ReadFile("testdata/incidents/worker-capacity/alert.yaml")
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(string(alert), "service: demo-worker", "service: other-service", 1)
	if err := os.WriteFile(filepath.Join(dir, "worker-capacity", "alert.yaml"), []byte(other), 0o644); err != nil {
		t.Fatal(err)
	}
	out := run(t, Config{IncidentsDir: dir, KnowledgeDir: c.KnowledgeDir}, "worker-capacity")
	if !strings.Contains(out, "Procedure: no matching procedure.") || strings.Contains(out, "→") {
		t.Errorf("output:\n%s", out)
	}
}

func TestReplayImportsNoClusterClients(t *testing.T) {
	t.Chdir("../..")
	out, err := exec.Command("go", "list", "-deps", "./cmd/replay").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Fields(string(out)) {
		for _, bad := range []string{"k8s.io/", "sigs.k8s.io/", "github.com/prometheus/"} {
			if strings.HasPrefix(p, bad) {
				t.Errorf("cmd/replay depends on %s", p)
			}
		}
	}
}
