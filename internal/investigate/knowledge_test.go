package investigate

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

const testPlaybookFile = "test.worker-capacity.yaml"

// loadChanged writes the test knowledge, changed by change, into a fresh
// directory and loads it. An empty text leaves its file out. The playbook is
// written under the name change returns as its third value, or its usual
// name when that is empty.
func loadChanged(t *testing.T, change func(queries, playbook string) (string, string, string)) (*Knowledge, string, error) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join("testdata", "knowledge")
	q, err := os.ReadFile(filepath.Join(src, "queries.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := os.ReadFile(filepath.Join(src, "playbooks", testPlaybookFile))
	if err != nil {
		t.Fatal(err)
	}
	qs, ps, name := change(string(q), string(p))
	if name == "" {
		name = testPlaybookFile
	}
	if err := os.MkdirAll(filepath.Join(dir, "playbooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{"queries.yaml": qs, filepath.Join("playbooks", name): ps} {
		if text == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	k, err := LoadKnowledge(dir)
	return k, dir, err
}

// replaceOnce replaces old in s once and fails the test if old is absent.
func replaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	if !strings.Contains(s, old) {
		t.Fatalf("test setup: %q not found", old)
	}
	return strings.Replace(s, old, new, 1)
}

// TestLoadKnowledgeRejectsTextABriefWouldRefuse: every knowledge text a brief
// prints is checked when the knowledge is loaded, so a brief can never fail
// on it during an incident. The error names the file and the field.
func TestLoadKnowledgeRejectsTextABriefWouldRefuse(t *testing.T) {
	inQueries := func(old, new string) func(*testing.T) func(string, string) (string, string, string) {
		return func(t *testing.T) func(string, string) (string, string, string) {
			return func(q, p string) (string, string, string) { return replaceOnce(t, q, old, new), p, "" }
		}
	}
	inPlaybook := func(old, new string) func(*testing.T) func(string, string) (string, string, string) {
		return func(t *testing.T) func(string, string) (string, string, string) {
			return func(q, p string) (string, string, string) { return q, replaceOnce(t, p, old, new), "" }
		}
	}
	tests := []struct {
		name   string
		change func(*testing.T) func(string, string) (string, string, string)
		file   string // queries.yaml or the playbook file name
		wants  []string
	}{
		{"description missing", inQueries("    description: Ready worker replicas\n", ""),
			"queries.yaml", []string{`"worker.ready_replicas"`, "description"}},
		{"number in a description", inQueries("description: Oldest message age\n", "description: Requests over 5 minutes\n"),
			"queries.yaml", []string{`"queue.oldest_message_age"`, "description", "5"}},
		{"non-printable character in a description", inQueries("description: Average enqueue rate", `description: "Average\u0007 enqueue rate"`),
			"queries.yaml", []string{`"queue.enqueue_rate"`, "description"}},
		{"non-printable character in a unit", inQueries("unit: msg/s", `unit: "msg/s\u202e"`),
			"queries.yaml", []string{`"queue.enqueue_rate"`, "unit"}},
		{"non-printable character in a query ID", inQueries("queries:\n", "queries:\n  - {id: \"extra\\tquery\", unit: s, aggregate: last, description: Extra, source: prometheus, expr: up}\n"),
			"queries.yaml", []string{"id"}},
		{"number in the impact statement", inPlaybook("statement: Messages are waiting to be processed.", "statement: Over 100 messages are waiting."),
			testPlaybookFile, []string{"impact.statement", "100"}},
		{"number in the hypothesis", inPlaybook("hypothesis: Producers add", "hypothesis: 3 producers add"),
			testPlaybookFile, []string{"hypothesis", "3"}},
		{"decimal number in an otherwise hypothesis", inPlaybook("hypothesis: Workers are waiting for database connections;", "hypothesis: Workers wait 2.5 s for database connections;"),
			testPlaybookFile, []string{"conditions[1].otherwise.hypothesis", "2.5"}},
		{"newline in the hypothesis", inPlaybook("hypothesis: Producers add messages faster than the workers consume them and the database has headroom.", `hypothesis: "Producers add messages\nNext step: none."`),
			testPlaybookFile, []string{"hypothesis"}},
		{"non-printable character in the playbook ID", inPlaybook("id: test.worker-capacity", `id: "test.worker\u202e-capacity"`),
			testPlaybookFile, []string{"id"}},
		{"non-printable character in the action ID", inPlaybook("id: test.scale-worker", `id: "test.scale\nworker"`),
			testPlaybookFile, []string{"action.id"}},
		{"non-printable character in the action type", inPlaybook("type: SetDeploymentReplicas", `type: "SetDeployment\u200bReplicas"`),
			testPlaybookFile, []string{"action.type"}},
		{"non-printable character in the action target", inPlaybook("target: staging-demo/demo-worker", `target: "staging-demo/demo-worker\u202e"`),
			testPlaybookFile, []string{"action.target"}},
		{"non-printable character in verify.within", inPlaybook("within: 5m", `within: "5m\r"`),
			testPlaybookFile, []string{"verify.within"}},
		{"non-printable character in a verify check", inPlaybook("- worker.three_replicas_ready", `- "worker.three_replicas_ready\u001b[2J"`),
			testPlaybookFile, []string{"verify.checks[0]"}},
		{"non-printable character in the playbook file name", func(t *testing.T) func(string, string) (string, string, string) {
			return func(q, p string) (string, string, string) { return q, p, "test\u202e.yaml" }
		}, "test\u202e.yaml", []string{"file name"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, dir, err := loadChanged(t, tt.change(t))
			if err == nil {
				t.Fatal("LoadKnowledge accepted the knowledge")
			}
			path := filepath.Join(dir, "queries.yaml")
			if tt.file != "queries.yaml" {
				path = filepath.Join(dir, "playbooks", tt.file)
			}
			for _, want := range append([]string{path}, tt.wants...) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
		})
	}
}

// TestLoadKnowledgeAcceptsDigitsInsideAWord: "p95" is a name, not a number,
// to the renderer and so to the loader.
func TestLoadKnowledgeAcceptsDigitsInsideAWord(t *testing.T) {
	k, _, err := loadChanged(t, func(q, p string) (string, string, string) {
		return q, replaceOnce(t, p, "hypothesis: Producers add", "hypothesis: The p95 wait is low; producers add"), ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(k.Playbooks[0].Hypothesis, "p95") {
		t.Errorf("hypothesis = %q", k.Playbooks[0].Hypothesis)
	}
	if _, err := LoadKnowledge(filepath.Join("testdata", "knowledge")); err != nil {
		t.Errorf("test knowledge: %v", err)
	}
}

// violating returns a value for which c does not hold, and holding one for which it does.
func violating(t *testing.T, c playbook.Condition) (fails, holds float64) {
	t.Helper()
	th := *c.Threshold
	switch c.Op {
	case "==":
		return th + 1, th
	case ">=":
		return th - 1, th
	case "<=":
		return th + 1, th
	case ">":
		return th, th + 1
	case "<":
		return th, th - 1
	}
	t.Fatalf("unknown op %q", c.Op)
	return 0, 0
}

// recordedIncident is an Incident whose stored investigation the controller
// would have written for pb with these values; a query without a value is
// missing.
func recordedIncident(k *Knowledge, pb *playbook.Playbook, values map[string]float64) *v1alpha1.Incident {
	inc := storedIncident(k)
	inv := inc.Status.Investigation
	inv.Playbook = &v1alpha1.PlaybookRef{ID: pb.ID, Version: int32(pb.Version), Revision: pb.Revision}
	inv.Outcome = v1alpha1.OutcomeComplete
	inv.Evidence = nil
	var evs []evidence.Evidence
	for i, id := range pb.Evidence {
		q, _ := k.Catalog.Query(id)
		e := evidence.Evidence{ID: "E" + strconv.Itoa(i+1), Source: q.Source, QueryID: id, Unit: q.Unit, State: evidence.StateMissing}
		if v, ok := values[id]; ok {
			e.State, e.Value, e.ObservedAt = evidence.StateAvailable, v, briefWindow.Add(-10*time.Second)
		} else {
			inv.Outcome = v1alpha1.OutcomePartial
		}
		evs = append(evs, e)
		inv.Evidence = append(inv.Evidence, record(e))
	}
	d := decisionRecord(playbook.Evaluate(pb, evs))
	inv.Decision = &d
	return inc
}

// TestKnowledgeRendersEveryDecision renders, from the test knowledge, a brief
// for every decision its playbook can reach: the action, the read for missing
// evidence, the read of every failed condition, and no procedure. A new
// knowledge field that reaches a brief is caught here by rendering.
func TestKnowledgeRendersEveryDecision(t *testing.T) {
	k := knowledge(t)
	kinds := map[string]bool{}
	for _, pb := range k.Playbooks {
		holding := map[string]float64{}
		for _, id := range pb.Evidence {
			holding[id] = 1
		}
		for _, c := range pb.Conditions {
			_, holds := violating(t, c)
			holding[c.Evidence] = holds
		}
		render := func(name string, values map[string]float64, wantKind string) {
			t.Run(pb.ID+"/"+name, func(t *testing.T) {
				inc := recordedIncident(k, pb, values)
				if got := inc.Status.Investigation.Decision.Kind; got != wantKind {
					t.Fatalf("decision kind = %s, want %s", got, wantKind)
				}
				renderBrief(t, inc, k)
				kinds[wantKind] = true
			})
		}
		render("every condition holds", holding, "action")
		missing := maps.Clone(holding)
		delete(missing, pb.Evidence[0])
		render("evidence missing", missing, "query")
		for i, c := range pb.Conditions {
			values := maps.Clone(holding)
			values[c.Evidence], _ = violating(t, c)
			render(fmt.Sprintf("condition %d fails", i), values, "query")
		}
	}
	t.Run("no procedure", func(t *testing.T) {
		renderBrief(t, noProcedureIncident(), k)
		kinds["none"] = true
	})
	for _, kind := range []string{"action", "query", "none"} {
		if !kinds[kind] {
			t.Errorf("no brief rendered for decision kind %s", kind)
		}
	}
}
