package triage_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/triage"
)

// kinds are the v1alpha1.Finding* constants in their declared order.
var kinds = []v1alpha1.FindingKind{
	v1alpha1.FindingCrashLoop, v1alpha1.FindingImagePull, v1alpha1.FindingOOMKilled,
	v1alpha1.FindingUnschedulable, v1alpha1.FindingReplicasNotReady, v1alpha1.FindingRolloutInWindow,
	v1alpha1.FindingAutoscalerAtMax, v1alpha1.FindingRecurring, v1alpha1.FindingConcurrentIncidents,
}

// TestQueries pins the built-in set to the table of the design: IDs, order,
// sources, reads, units and descriptions.
func TestQueries(t *testing.T) {
	const k8s, own, table = evidence.SourceKubernetes, evidence.SourceOlorin, evidence.ShapeTable
	want := []struct {
		id, queryID, source, read, shape, unit, description string
	}{
		{"T1", "triage.replicas_desired", k8s, "deployment.desiredReplicas", "", "replicas", "Desired replicas"},
		{"T2", "triage.replicas_ready", k8s, "deployment.readyReplicas", "", "replicas", "Ready replicas"},
		{"T3", "triage.pods_restarts", k8s, "pods.restarts", "", "restarts", "Container restarts"},
		{"T4", "triage.pods_waiting", k8s, "pods.waitingByReason", table, "pods", "Pods waiting, by reason"},
		{"T5", "triage.pods_terminated", k8s, "pods.terminatedByReason", table, "pods", "Pods last terminated in the window, by reason"},
		{"T6", "triage.pods_unschedulable", k8s, "pods.unschedulable", "", "pods", "Pods that cannot be scheduled"},
		{"T7", "triage.rollout_age", k8s, "rollout.ageSeconds", "", "s", "Age of the newest rollout"},
		{"T8", "triage.rollout_revisions", k8s, "rollout.revisionsInWindow", "", "revisions", "Rollouts started in the window"},
		{"T9", "triage.hpa_desired", k8s, "hpa.desiredReplicas", "", "replicas", "Replicas the autoscaler wants"},
		{"T10", "triage.hpa_max", k8s, "hpa.maxReplicas", "", "replicas", "Autoscaler maximum"},
		{"T11", "triage.events", k8s, "events.byReason", table, "events", "Events about the workload, by reason"},
		{"T12", "triage.earlier_episodes", own, "incidents.earlierEpisodes", "", "episodes", "Earlier episodes of this alert"},
		{"T13", "triage.firing_elsewhere", own, "incidents.firingElsewhere", "", "incidents", "Other incidents firing in this environment"},
	}
	got := triage.Queries()
	if len(got) != len(want) {
		t.Fatalf("%d queries, want %d", len(got), len(want))
	}
	for i, w := range want {
		q := got[i]
		if id := triage.ID(i); id != w.id {
			t.Errorf("ID(%d) = %q, want %q", i, id, w.id)
		}
		if q.ID != w.queryID || q.Source != w.source || q.Read != w.read || q.Shape != w.shape ||
			q.Unit != w.unit || q.Description != w.description {
			t.Errorf("%s: got %+v\nwant %+v", w.id, q, w)
		}
		if q.Aggregate != "last" {
			t.Errorf("%s: aggregate %q, want last", w.id, q.Aggregate)
		}
		if q.Expr != "" || q.By != "" {
			t.Errorf("%s: a built-in read has no expr and no by, got %q and %q", w.id, q.Expr, q.By)
		}
		// What LoadCatalog sets on an entry that leaves them out.
		if q.Series != q.ID || q.MaxAge != evidence.DefaultMaxAge {
			t.Errorf("%s: series %q and maxAge %v, want the catalogue's defaults", w.id, q.Series, q.MaxAge)
		}
		if d, ok := triage.Describe(q.ID); !ok || d != w.description {
			t.Errorf("Describe(%q) = %q, %v", q.ID, d, ok)
		}
	}
}

// TestQueryInvariants holds for whatever the set becomes: it fits the CRD,
// its IDs are unique, its text carries no number, and every read is one a
// source answers.
func TestQueryInvariants(t *testing.T) {
	qs := triage.Queries()
	if len(qs) == 0 || len(qs) > v1alpha1.MaxTriageRecords {
		t.Fatalf("%d queries, want 1 to %d", len(qs), v1alpha1.MaxTriageRecords)
	}
	seen := map[string]bool{}
	for i, q := range qs {
		if seen[q.ID] {
			t.Errorf("duplicate query ID %q", q.ID)
		}
		seen[q.ID] = true
		if !strings.HasPrefix(q.ID, "triage.") {
			t.Errorf("query ID %q does not start with triage.", q.ID)
		}
		if id := triage.ID(i); id != "T"+strconv.Itoa(i+1) {
			t.Errorf("ID(%d) = %q", i, id)
		}
		if q.Description == "" || !plain(q.Description) || !brief.FreeOfNumbers(q.Description) {
			t.Errorf("%s: description %q is empty, not printable or holds a number", q.ID, q.Description)
		}
		if q.Unit == "" || !plain(q.Unit) || !brief.FreeOfNumbers(q.Unit) {
			t.Errorf("%s: unit %q is empty, not printable or holds a number", q.ID, q.Unit)
		}
		switch q.Source {
		case evidence.SourceKubernetes:
			if !evidence.IsKubernetesRead(q.Read) {
				t.Errorf("%s: %q is not a read of the kubernetes source", q.ID, q.Read)
			}
		case evidence.SourceOlorin:
			if q.Read != evidence.ReadIncidentsEarlierEpisodes && q.Read != evidence.ReadIncidentsFiringElsewhere {
				t.Errorf("%s: %q is not a read of the incident store", q.ID, q.Read)
			}
		default:
			t.Errorf("%s: source %q, want kubernetes or olorin", q.ID, q.Source)
		}
		if q.IsTable() != evidence.IsTableRead(q.Read) {
			t.Errorf("%s: shape %q does not fit read %q", q.ID, q.Shape, q.Read)
		}
		if q.Shape != "" && q.Shape != evidence.ShapeTable {
			t.Errorf("%s: shape %q", q.ID, q.Shape)
		}
	}
}

func TestQueriesIsACopy(t *testing.T) {
	a := triage.Queries()
	a[0].ID, a[0].Description = "changed", "changed"
	a = append(a[:1], a[2:]...)
	b := triage.Queries()
	if len(b) != len(a)+1 || b[0].ID != "triage.replicas_desired" || b[1].ID != "triage.replicas_ready" {
		t.Fatalf("a caller's change reached the built-in set: %+v", b[:2])
	}
	if d, _ := triage.Describe("triage.replicas_desired"); d != "Desired replicas" {
		t.Fatalf("a caller's change reached Describe: %q", d)
	}
}

func TestDescribeUnknown(t *testing.T) {
	for _, id := range []string{"", "worker.queue_depth", "triage.", "triage.replicas", "T1"} {
		if d, ok := triage.Describe(id); ok || d != "" {
			t.Errorf("Describe(%q) = %q, %v; want none", id, d, ok)
		}
	}
}

func TestID(t *testing.T) {
	for i, want := range map[int]string{0: "T1", 1: "T2", 9: "T10", 12: "T13", -1: ""} {
		if got := triage.ID(i); got != want {
			t.Errorf("ID(%d) = %q, want %q", i, got, want)
		}
	}
}

// TestSentences: every kind of the API has fixed wording a brief may print.
func TestSentences(t *testing.T) {
	want := map[v1alpha1.FindingKind]string{
		v1alpha1.FindingCrashLoop:           "Containers are restarting in a crash loop.",
		v1alpha1.FindingImagePull:           "Pods cannot pull their image.",
		v1alpha1.FindingOOMKilled:           "Containers were killed for running out of memory.",
		v1alpha1.FindingUnschedulable:       "Pods cannot be scheduled onto a node.",
		v1alpha1.FindingReplicasNotReady:    "Fewer replicas are ready than desired.",
		v1alpha1.FindingRolloutInWindow:     "A rollout started during the evidence window.",
		v1alpha1.FindingAutoscalerAtMax:     "The autoscaler is at its maximum.",
		v1alpha1.FindingRecurring:           "This alert has fired for this service before.",
		v1alpha1.FindingConcurrentIncidents: "Other incidents are firing in the same cluster and environment.",
	}
	if len(want) != len(kinds) {
		t.Fatalf("the test knows %d sentences for %d kinds", len(want), len(kinds))
	}
	seen := map[string]bool{}
	for _, k := range kinds {
		s := triage.Sentence(k)
		if s != want[k] {
			t.Errorf("Sentence(%s) = %q, want %q", k, s, want[k])
		}
		if s == "" || !plain(s) || !brief.FreeOfNumbers(s) || !strings.HasSuffix(s, ".") {
			t.Errorf("Sentence(%s) = %q: empty, not printable, holds a number or lacks its full stop", k, s)
		}
		if seen[s] {
			t.Errorf("Sentence(%s) repeats another kind's wording", k)
		}
		seen[s] = true
	}
	for _, k := range []v1alpha1.FindingKind{"", "crashloop", "Throttled"} {
		if s := triage.Sentence(k); s != "" {
			t.Errorf("Sentence(%q) = %q, want none", k, s)
		}
	}
}

// TestDoesNotImportBrief: the brief is built from triage, never the other
// way round. Only this test package may use internal/brief.
func TestDoesNotImportBrief(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no source files found: %v", err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			if path, _ := strconv.Unquote(imp.Path.Value); strings.HasSuffix(path, "/internal/brief") {
				t.Errorf("%s imports %s", f, path)
			}
		}
	}
}

// plain reports whether s is printable ASCII only: nothing a terminal, Slack
// or a model could read as anything but the words.
func plain(s string) bool {
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}
