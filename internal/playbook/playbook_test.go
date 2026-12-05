package playbook

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/internal/evidence"
)

const (
	catalogPath  = "../../examples/demo/knowledge/queries.yaml"
	playbookDir  = "../../examples/demo/knowledge/playbooks"
	playbookPath = playbookDir + "/demo.worker-capacity.yaml"
)

func catalog(t *testing.T) *evidence.Catalog {
	t.Helper()
	c, err := evidence.LoadCatalog(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func demo(t *testing.T) *Playbook {
	t.Helper()
	pb, err := Load(playbookPath, catalog(t))
	if err != nil {
		t.Fatal(err)
	}
	return pb
}

// collect gathers the playbook's evidence from a real scenario fixture.
func collect(t *testing.T, pb *Playbook, scenario string) []evidence.Evidence {
	t.Helper()
	src, err := evidence.NewFixtureSource("../../testdata/incidents/"+scenario+"/measurements.yaml", "m.yaml", catalog(t))
	if err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 1, 15, 10, 5, 30, 0, time.UTC)
	ev, err := src.Collect(pb.Evidence, evidence.Window{Start: end.Add(-15*time.Minute - 30*time.Second), End: end})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func byQuery(t *testing.T, ev []evidence.Evidence, id string) *evidence.Evidence {
	t.Helper()
	for i := range ev {
		if ev[i].QueryID == id {
			return &ev[i]
		}
	}
	t.Fatalf("no evidence for %s", id)
	return nil
}

func TestLoadDemoPlaybook(t *testing.T) {
	pb := demo(t)
	if pb.ID != "demo.worker-capacity" || pb.Version != 1 {
		t.Errorf("id %q version %d", pb.ID, pb.Version)
	}
	if !regexp.MustCompile(`^sha256:[0-9a-f]{12}$`).MatchString(pb.Revision) {
		t.Errorf("revision %q", pb.Revision)
	}
	if pb.Path != playbookPath {
		t.Errorf("path %q", pb.Path)
	}
	want := Action{ID: "demo.scale-worker", Type: "SetDeploymentReplicas", Target: "staging-demo/demo-worker", From: 2, To: 3, RequiresApproval: true}
	if pb.Action != want {
		t.Errorf("action %+v", pb.Action)
	}
	if len(pb.Evidence) != 8 || len(pb.Conditions) != 4 {
		t.Errorf("%d evidence, %d conditions", len(pb.Evidence), len(pb.Conditions))
	}
}

func TestMatchByAlertAndService(t *testing.T) {
	pbs, err := LoadDir(playbookDir, catalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Match(pbs, "OldestMessageAgeHigh", "demo-worker"); err != nil || got == nil || got.ID != "demo.worker-capacity" {
		t.Errorf("expected demo.worker-capacity, got %v", got)
	}
	if got, _ := Match(pbs, "OldestMessageAgeHigh", "other-service"); got != nil {
		t.Errorf("other service matched %s", got.ID)
	}
	if got, _ := Match(pbs, "SomethingElse", "demo-worker"); got != nil {
		t.Errorf("other alert matched %s", got.ID)
	}
}

func TestEvaluateWorkerCapacityRecommendsAction(t *testing.T) {
	pb := demo(t)
	d := Evaluate(pb, collect(t, pb, "worker-capacity"))
	if d.Kind != StepAction || d.ActionID != "demo.scale-worker" || d.QueryID != "" {
		t.Errorf("decision %+v", d)
	}
	if len(d.Missing) != 0 {
		t.Errorf("missing %v", d.Missing)
	}
	if d.Hypothesis != pb.Hypothesis {
		t.Errorf("hypothesis %q", d.Hypothesis)
	}
}

func TestEvaluateDBSaturationRecommendsPoolRead(t *testing.T) {
	pb := demo(t)
	d := Evaluate(pb, collect(t, pb, "db-saturation"))
	if d.Kind != StepQuery || d.QueryID != "database.pool_connections_by_client" || d.ActionID != "" {
		t.Errorf("decision %+v", d)
	}
	if d.FailedCondition == nil || d.FailedCondition.Evidence != "database.connection_wait_p95" {
		t.Errorf("failed condition %+v", d.FailedCondition)
	}
	if !strings.Contains(d.Hypothesis, "waiting for database connections") {
		t.Errorf("hypothesis %q", d.Hypothesis)
	}
}

func TestEvaluateMissingHeadroomFailsClosed(t *testing.T) {
	for _, state := range []evidence.State{evidence.StateMissing, evidence.StateError} {
		pb := demo(t)
		ev := collect(t, pb, "worker-capacity")
		byQuery(t, ev, "database.connection_headroom").State = state
		d := Evaluate(pb, ev)
		if d.Kind != StepQuery || d.QueryID != "database.connection_headroom" || d.ActionID != "" {
			t.Errorf("%s: decision %+v", state, d)
		}
		if !reflect.DeepEqual(d.Missing, []string{"E8"}) {
			t.Errorf("%s: missing %v", state, d.Missing)
		}
	}
}

func TestEvaluateMissingNonConditionEvidenceFailsClosed(t *testing.T) {
	pb := demo(t)
	ev := collect(t, pb, "worker-capacity")
	byQuery(t, ev, "queue.enqueue_rate").State = evidence.StateMissing
	d := Evaluate(pb, ev)
	if d.Kind != StepQuery || d.QueryID != "queue.enqueue_rate" || d.ActionID != "" {
		t.Errorf("decision %+v", d)
	}
}

func TestEvaluateReplicaMismatchBlocksAction(t *testing.T) {
	pb := demo(t)
	ev := collect(t, pb, "worker-capacity")
	byQuery(t, ev, "worker.ready_replicas").Value = 3
	d := Evaluate(pb, ev)
	if d.Kind != StepQuery || d.QueryID != "worker.ready_replicas" || d.ActionID != "" {
		t.Errorf("decision %+v", d)
	}
}

func TestEvaluateWithoutEvidenceFailsClosed(t *testing.T) {
	pb := demo(t)
	d := Evaluate(pb, nil)
	if d.Kind != StepQuery || d.ActionID != "" || d.QueryID != "queue.oldest_message_age" {
		t.Errorf("decision %+v", d)
	}
}

func TestLoadRejectsUnknownQueryID(t *testing.T) {
	_, err := Load("testdata/unknown-query.yaml", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "nope.query") || !strings.Contains(err.Error(), "testdata/unknown-query.yaml") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRejectsUnknownOp(t *testing.T) {
	_, err := Load("testdata/unknown-op.yaml", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "~=") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRejectsConditionOnUnlistedEvidence(t *testing.T) {
	_, err := Load("testdata/unlisted-evidence.yaml", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "worker.ready_replicas") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRejectsActionWithoutConditions(t *testing.T) {
	_, err := Load("testdata/no-conditions.yaml", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "condition") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRejectsConditionWithoutThreshold(t *testing.T) {
	_, err := Load("testdata/no-threshold.yaml", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "threshold") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRejectsActionWithoutReplicaChange(t *testing.T) {
	_, err := Load("testdata/no-replicas.yaml", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "from") {
		t.Fatalf("err = %v", err)
	}
}

func TestMatchAmbiguousIsError(t *testing.T) {
	a, b := demo(t), demo(t)
	b.ID = "demo.other"
	got, err := Match([]*Playbook{a, b}, "OldestMessageAgeHigh", "demo-worker")
	if err == nil || got != nil || !strings.Contains(err.Error(), "demo.other") {
		t.Fatalf("got %v, err = %v", got, err)
	}
}

func TestLoadDirRejectsDuplicateIDs(t *testing.T) {
	data, err := os.ReadFile(playbookPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"a.yaml", "b.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadDir(dir, catalog(t)); err == nil || !strings.Contains(err.Error(), "demo.worker-capacity") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRejectsActionWithOmittedFrom(t *testing.T) {
	// "to: 3" alone must not load as a change from 0 replicas.
	_, err := Load("testdata/no-from.yaml", catalog(t))
	if err == nil || !strings.Contains(err.Error(), "from") {
		t.Fatalf("err = %v", err)
	}
}

const tableCatalog = `queries:
  - {id: a.value, unit: s, aggregate: last, description: A}
  - {id: b.value, unit: s, aggregate: last, description: B}
  - {id: c.by_client, unit: conns, aggregate: last, description: C by client, source: prometheus, expr: "sum by (client) (c)", shape: table, by: client}
`

// tablePlaybook is a minimal playbook; the three %s are the evidence list's
// extra entry, the impact baseline and the otherwise query.
const tablePlaybook = `id: t.table
version: 1
match: {alert: A, service: s}
evidence: [a.value, b.value%s]
impact: {statement: x, symptom: a.value, baseline: %s}
hypothesis: h
conditions:
  - evidence: a.value
    op: ">="
    threshold: 1
    otherwise: {query: %s, hypothesis: h2}
action: {id: act, type: SetDeploymentReplicas, target: ns/d, from: 1, to: 2}
`

func loadTablePlaybook(t *testing.T, body string) error {
	t.Helper()
	dir := t.TempDir()
	cp := filepath.Join(dir, "queries.yaml")
	if err := os.WriteFile(cp, []byte(tableCatalog), 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := evidence.LoadCatalog(cp)
	if err != nil {
		t.Fatal(err)
	}
	pp := filepath.Join(dir, "pb.yaml")
	if err := os.WriteFile(pp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Load(pp, cat)
	return err
}

func TestLoadTableQueries(t *testing.T) {
	// A table may be the read a failed condition points at.
	if err := loadTablePlaybook(t, fmt.Sprintf(tablePlaybook, "", "b.value", "c.by_client")); err != nil {
		t.Errorf("otherwise.query: %v, want it accepted", err)
	}
	rejected := map[string]string{
		"in evidence":     fmt.Sprintf(tablePlaybook, ", c.by_client", "b.value", "b.value"),
		"as the baseline": fmt.Sprintf(tablePlaybook, ", c.by_client", "c.by_client", "b.value"),
		"as the symptom":  strings.Replace(fmt.Sprintf(tablePlaybook, ", c.by_client", "b.value", "b.value"), "symptom: a.value", "symptom: c.by_client", 1),
		"in a condition": strings.Replace(fmt.Sprintf(tablePlaybook, ", c.by_client", "b.value", "b.value"),
			"- evidence: a.value", "- evidence: c.by_client", 1),
	}
	for name, body := range rejected {
		t.Run(name, func(t *testing.T) {
			err := loadTablePlaybook(t, body)
			if err == nil || !strings.Contains(err.Error(), "c.by_client") || !strings.Contains(err.Error(), "table") {
				t.Fatalf("err = %v, want an error naming the table query c.by_client", err)
			}
		})
	}
}
