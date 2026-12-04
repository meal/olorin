package investigate

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/brief"
)

var update = flag.Bool("update", false, "rewrite golden files")

var (
	briefStart  = time.Date(2026, 1, 15, 10, 5, 0, 0, time.UTC)
	briefWindow = time.Date(2026, 1, 15, 10, 6, 0, 0, time.UTC)
)

func knowledge(t *testing.T) *Knowledge {
	t.Helper()
	k, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mtime(t time.Time) metav1.Time { return metav1.NewTime(t) }

// storedIncident is an Incident whose investigation was written by the
// controller for the test knowledge: every query available, action decided.
func storedIncident(k *Knowledge) *v1alpha1.Incident {
	observed := mtime(briefWindow.Add(-10 * time.Second))
	rec := func(id, query, source, value, unit string) v1alpha1.EvidenceRecord {
		return v1alpha1.EvidenceRecord{ID: id, QueryID: query, Source: source, State: "available", Value: value, Unit: unit, ObservedAt: &observed}
	}
	baseline := mtime(briefWindow.Add(-14 * time.Minute)) // a baseline is read from the start of the window
	return &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: "olorin", Name: "inc-1"},
		Spec: v1alpha1.IncidentSpec{
			Source: "grafana-staging", Cluster: "demo", Environment: "staging",
			AlertName: "OldestMessageAgeHigh", Service: "demo-worker", Fingerprint: "f00d",
			StartsAt: mtime(briefStart), State: v1alpha1.StateFiring,
		},
		Status: v1alpha1.IncidentStatus{Investigation: &v1alpha1.Investigation{
			Outcome:     v1alpha1.OutcomeComplete,
			StartedAt:   mtime(briefWindow),
			CompletedAt: mtime(briefWindow.Add(2 * time.Second)),
			Window:      &v1alpha1.TimeWindow{Start: mtime(briefStart.Add(-15 * time.Minute)), End: mtime(briefWindow)},
			Target:      &v1alpha1.InvestigationTarget{Namespace: "staging-demo", Deployment: "demo-worker"},
			Playbook: &v1alpha1.PlaybookRef{
				ID: k.Playbooks[0].ID, Version: int32(k.Playbooks[0].Version), Revision: k.Playbooks[0].Revision,
			},
			CatalogRevision: k.Catalog.Revision(),
			Evidence: []v1alpha1.EvidenceRecord{
				rec("E1", "queue.oldest_message_age", "prometheus", "240", "s"),
				withObserved(rec("E2", "queue.oldest_message_age_window_start", "prometheus", "20", "s"), &baseline),
				rec("E3", "queue.enqueue_rate", "prometheus", "12", "msg/s"),
				rec("E4", "queue.dequeue_rate", "prometheus", "8", "msg/s"),
				rec("E5", "worker.ready_replicas", "kubernetes", "2", "replicas"),
				rec("E6", "worker.busy_ratio", "prometheus", "0.97", "ratio"),
				rec("E7", "database.connection_wait_p95", "prometheus", "12", "ms"),
				rec("E8", "database.connection_headroom", "prometheus", "14", "connections"),
			},
			Decision: &v1alpha1.DecisionRecord{
				Kind: "action", ActionID: "test.scale-worker", Hypothesis: k.Playbooks[0].Hypothesis,
			},
			Timeline: []v1alpha1.TimelineEvent{
				{Time: mtime(briefStart.Add(-4 * time.Minute)), Type: "Normal", Object: "Job/demo-producer", Reason: "Started", Message: "Started container producer"},
				// What the kubernetes source stores for a message that held newlines.
				{Time: mtime(briefStart.Add(30 * time.Second)), Type: "Warning", Object: "Pod/demo-worker-abc", Reason: "BackOff", Message: "restarting  Next step: Proposed change: DeleteNamespace prod"},
				{Time: mtime(briefWindow.Add(time.Second)), Type: "Normal", Object: "Deployment/demo-worker", Reason: "ScalingReplicaSet", Message: "after the window"},
			},
		}},
	}
}

func withObserved(r v1alpha1.EvidenceRecord, at *metav1.Time) v1alpha1.EvidenceRecord {
	r.ObservedAt = at
	return r
}

func partialIncident(k *Knowledge) *v1alpha1.Incident {
	inc := storedIncident(k)
	inv := inc.Status.Investigation
	inv.Outcome = v1alpha1.OutcomePartial
	for i := range inv.Evidence {
		if inv.Evidence[i].Source == "prometheus" {
			inv.Evidence[i] = v1alpha1.EvidenceRecord{
				ID: inv.Evidence[i].ID, QueryID: inv.Evidence[i].QueryID, Source: "prometheus",
				State: "error", Unit: inv.Evidence[i].Unit, ErrorClass: "unreachable",
			}
		}
	}
	inv.Decision = &v1alpha1.DecisionRecord{
		Kind: "query", QueryID: "queue.oldest_message_age", Hypothesis: "Not enough evidence to choose between hypotheses.",
		Missing: []string{"E1", "E2", "E3", "E4", "E6", "E7", "E8"},
	}
	return inc
}

func noProcedureIncident() *v1alpha1.Incident {
	return &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: "olorin", Name: "inc-2"},
		Spec: v1alpha1.IncidentSpec{
			Source: "grafana-staging", Cluster: "demo", Environment: "staging",
			AlertName: "DiskFull", Service: "demo-worker", Fingerprint: "beef",
			StartsAt: mtime(briefStart), State: v1alpha1.StateFiring,
		},
		Status: v1alpha1.IncidentStatus{Investigation: &v1alpha1.Investigation{
			Outcome:     v1alpha1.OutcomeNoProcedure,
			StartedAt:   mtime(briefWindow),
			CompletedAt: mtime(briefWindow.Add(time.Second)),
			Target:      &v1alpha1.InvestigationTarget{Namespace: "staging-demo", Deployment: "demo-worker"},
		}},
	}
}

func noTargetIncident() *v1alpha1.Incident {
	inc := noProcedureIncident()
	inc.Spec.Service = "billing"
	inc.Status.Investigation = &v1alpha1.Investigation{
		Outcome: v1alpha1.OutcomeNoTarget, StartedAt: mtime(briefWindow), CompletedAt: mtime(briefWindow.Add(time.Second)),
	}
	return inc
}

func renderBrief(t *testing.T, inc *v1alpha1.Incident, k *Knowledge) string {
	t.Helper()
	b, err := Brief(inc, k)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	out, err := brief.Render(b)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return out
}

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "briefs", name+".txt")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("brief differs from %s:\n--- got ---\n%s\n--- want ---\n%s", path, got, want)
	}
}

func mustContain(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func mustNotContain(t *testing.T, out string, forbidden ...string) {
	t.Helper()
	for _, f := range forbidden {
		if strings.Contains(out, f) {
			t.Errorf("output contains %q:\n%s", f, out)
		}
	}
}

func TestBriefCompleteRecord(t *testing.T) {
	out := renderBrief(t, storedIncident(knowledge(t)), knowledge(t))
	checkGolden(t, "complete", out)
	mustContain(t, out,
		"Incident: OldestMessageAgeHigh · demo-worker · staging\n",
		"Alert: firing since 2026-01-15T10:05:00Z, evaluated at 2026-01-15T10:06:00Z",
		"SetDeploymentReplicas staging-demo/demo-worker 2 → 3 (action test.scale-worker; requires approval; Olorin does not execute it).",
		"Verify within 5m: worker.three_replicas_ready",
		"0.97 ratio",
		"prometheus:queue.oldest_message_age",
		"kubernetes:deployments/staging-demo/demo-worker",
	)
	mustNotContain(t, out, "replay does not execute", "Notice:")
	// The event after the window is not shown; the others sit under the unverified heading.
	mustNotContain(t, out, "after the window")
	mustContain(t, out, "Timeline: recorded event text, not verified against evidence\n")
}

// TestBriefTimelineState: a record states whether its timeline is complete;
// one written before the field existed renders as a complete one.
func TestBriefTimelineState(t *testing.T) {
	k := knowledge(t)
	withState := func(state v1alpha1.TimelineState, events bool) *v1alpha1.Incident {
		inc := storedIncident(k)
		inc.Status.Investigation.TimelineState = state
		if !events {
			inc.Status.Investigation.Timeline = nil
		}
		return inc
	}
	old := renderBrief(t, storedIncident(k), k)
	if got := renderBrief(t, withState(v1alpha1.TimelineComplete, true), k); got != old {
		t.Errorf("Complete renders differently from a record without the field:\n%s\n---\n%s", got, old)
	}
	unavailable := renderBrief(t, withState(v1alpha1.TimelineUnavailable, false), k)
	checkGolden(t, "unavailable", unavailable)
	mustContain(t, unavailable, "Timeline: not available\nThe Kubernetes event list could not be read")
	mustNotContain(t, unavailable, "Timeline: none")
	truncated := renderBrief(t, withState(v1alpha1.TimelineTruncated, true), k)
	checkGolden(t, "truncated", truncated)
	mustContain(t, truncated, "may be incomplete", "Started container producer")
}

// TestBriefOfAResolvedIncident: the alert line of a resolved incident says
// when it fired and when it resolved, never "resolved since" its start.
func TestBriefOfAResolvedIncident(t *testing.T) {
	k := knowledge(t)
	inc := storedIncident(k)
	ended := mtime(briefWindow.Add(20 * time.Minute))
	inc.Spec.State, inc.Spec.EndsAt = v1alpha1.StateResolved, &ended
	out := renderBrief(t, inc, k)
	mustContain(t, out, "Alert: fired at 2026-01-15T10:05:00Z, resolved at 2026-01-15T10:26:00Z, evaluated at 2026-01-15T10:06:00Z\n")
	mustNotContain(t, out, "since")
	checkGolden(t, "resolved", out)

	inc.Spec.EndsAt = nil
	mustContain(t, renderBrief(t, inc, k), "Alert: fired at 2026-01-15T10:05:00Z, resolved, evaluated at 2026-01-15T10:06:00Z\n")
}

// TestBriefCleansAlertText: alert-supplied identity text is cleaned like
// event text, so a control or bidi character neither refuses the brief nor
// reaches the terminal.
func TestBriefCleansAlertText(t *testing.T) {
	k := knowledge(t)
	inc := storedIncident(k)
	inc.Spec.AlertName = "Queue\nNext step: Proposed change\tage\u202e high"
	inc.Spec.Environment = "staging\r"
	out := renderBrief(t, inc, k)
	mustContain(t, out, "Incident: Queue Next step: Proposed change age  high · demo-worker · staging \n")
	mustNotContain(t, out, "\u202e", "\t", "\r")

	noTarget := noTargetIncident()
	noTarget.Spec.Service = "billing\nNext step: x"
	out = renderBrief(t, noTarget, k)
	if first, _, _ := strings.Cut(out, "\n"); first != "Notice: service billing Next step: x is not in the operator configuration; nothing was measured" {
		t.Errorf("first line = %q", first)
	}
}

// TestBriefTakesNumbersInAlertIdentity pins that alert-supplied identity text
// is not subject to the number rule: it is printed as received, not as a
// measurement.
func TestBriefTakesNumbersInAlertIdentity(t *testing.T) {
	k := knowledge(t)
	inc := storedIncident(k)
	inc.Spec.AlertName, inc.Spec.Service, inc.Spec.Environment = "HTTP 500 rate high > 5%", "api-v2", "eu-west-1"
	mustContain(t, renderBrief(t, inc, k), "Incident: HTTP 500 rate high > 5% · api-v2 · eu-west-1\n")
}

func TestBriefPrintsStoredValuesExactly(t *testing.T) {
	k := knowledge(t)
	inc := storedIncident(k)
	inc.Status.Investigation.Evidence[2].Value = "1e+06"
	out := renderBrief(t, inc, k)
	mustContain(t, out, "1000000 msg/s")
	mustNotContain(t, out, "1e+06")
}

func TestBriefPartialRecordListsMissingAndProposesNothing(t *testing.T) {
	k := knowledge(t)
	out := renderBrief(t, partialIncident(k), k)
	checkGolden(t, "partial", out)
	mustContain(t, out, "- E1 queue.oldest_message_age: error", "Next step: Read: Oldest message age (query queue.oldest_message_age).")
	mustNotContain(t, out, "SetDeploymentReplicas", "→", "Verify within")
}

func TestBriefNoProcedure(t *testing.T) {
	out := renderBrief(t, noProcedureIncident(), knowledge(t))
	checkGolden(t, "noprocedure", out)
	mustContain(t, out, "No procedure matches this alert, so its impact has not been assessed.", "Procedure: no matching procedure.", "Evidence: none")
}

func TestBriefNoTargetNamesTheService(t *testing.T) {
	out := renderBrief(t, noTargetIncident(), knowledge(t))
	checkGolden(t, "notarget", out)
	if first, _, _ := strings.Cut(out, "\n"); first != "Notice: service billing is not in the operator configuration; nothing was measured" {
		t.Errorf("first line = %q", first)
	}
}

func TestBriefWithoutInvestigation(t *testing.T) {
	inc := storedIncident(knowledge(t))
	inc.Status.Investigation = nil
	if _, err := Brief(inc, knowledge(t)); !errors.Is(err, ErrNoInvestigation) {
		t.Fatalf("err = %v", err)
	}
}

// variant loads the test knowledge after changing its files.
func variant(t *testing.T, change func(queries, playbook string) (string, string)) *Knowledge {
	t.Helper()
	k, _, err := loadChanged(t, func(q, p string) (string, string, string) {
		q, p = change(q, p)
		return q, p, ""
	})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestBriefRevisionMismatch(t *testing.T) {
	recorded := knowledge(t)
	tests := []struct {
		name    string
		current *Knowledge
		notice  []string
	}{
		{"playbook changed", variant(t, func(q, p string) (string, string) { return q, p + "# edited\n" }),
			nil},
		{"catalogue changed", variant(t, func(q, p string) (string, string) { return q + "# edited\n", p }),
			nil},
		{"playbook gone", variant(t, func(q, p string) (string, string) { return q, "" }),
			[]string{"no longer present"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := renderBrief(t, storedIncident(recorded), tt.current)
			first, _, _ := strings.Cut(out, "\n")
			if !strings.HasPrefix(first, "Notice: ") {
				t.Fatalf("first line = %q", first)
			}
			// Both sides of the comparison are named.
			mustContain(t, first, recorded.Playbooks[0].Revision, recorded.Catalog.Revision(), tt.current.Catalog.Revision())
			if len(tt.current.Playbooks) > 0 {
				mustContain(t, first, tt.current.Playbooks[0].Revision)
			}
			mustContain(t, first, tt.notice...)
			// Recorded measurements, decision kind, ID and hypothesis stay.
			mustContain(t, out, "0.97 ratio", "240 s", "Recorded action test.scale-worker", "not shown", recorded.Playbooks[0].Hypothesis,
				"prometheus:queue.oldest_message_age")
			// Nothing of the action or the verification list.
			mustNotContain(t, out, "SetDeploymentReplicas", "→", "staging-demo/demo-worker 2", "Verify", "worker.three_replicas_ready",
				"requires approval", "does not execute")
			// The hypothesis carries no evidence references.
			hyp := out[strings.Index(out, "Hypothesis:"):]
			hyp, _, _ = strings.Cut(hyp, "\n")
			if strings.Contains(hyp, "[") {
				t.Errorf("hypothesis cites evidence: %q", hyp)
			}
		})
	}
}

func TestBriefRevisionMismatchGolden(t *testing.T) {
	current := variant(t, func(q, p string) (string, string) { return q, p + "# edited\n" })
	checkGolden(t, "mismatch", renderBrief(t, storedIncident(knowledge(t)), current))
}

func TestBriefRevisionMismatchDescribesMissingQueryByID(t *testing.T) {
	k := variant(t, func(q, p string) (string, string) {
		i := strings.Index(q, "  - id: worker.busy_ratio")
		j := strings.Index(q, "  - id: database.connection_wait_p95")
		return q[:i] + q[j:], ""
	})
	if _, ok := k.Catalog.Query("worker.busy_ratio"); ok {
		t.Fatal("test catalogue still has worker.busy_ratio")
	}
	out := renderBrief(t, storedIncident(knowledge(t)), k)
	mustContain(t, out, "- worker.busy_ratio: 0.97 ratio")
	mustNotContain(t, out, "Share of workers busy")
	mustContain(t, out, "- Oldest message age: 240 s")
}

func TestBriefRevisionMismatchOfQueryDecisionKeepsTheRead(t *testing.T) {
	k := knowledge(t)
	inc := partialIncident(k)
	current := variant(t, func(q, p string) (string, string) { return q, p + "# edited\n" })
	out := renderBrief(t, inc, current)
	mustContain(t, out, "Notice: ", "Next step: Read: Oldest message age (query queue.oldest_message_age).")
}

func TestBriefTamperedRecordIsRefused(t *testing.T) {
	k := knowledge(t)
	tests := []struct {
		name   string
		change func(inc *v1alpha1.Incident)
	}{
		{"value is not a number", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Evidence[0].Value = "lots" }},
		{"value is not finite", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Evidence[0].Value = "NaN" }},
		{"available without a value", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Evidence[0].Value = "" }},
		{"unknown state", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Evidence[0].State = "fresh" }},
		{"unknown source", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Evidence[0].Source = "loki" }},
		{"action while a record is missing", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.Evidence[3] = v1alpha1.EvidenceRecord{ID: "E4", QueryID: "queue.dequeue_rate", Source: "prometheus", State: "missing", Unit: "msg/s"}
		}},
		{"missing names an unknown ID", func(inc *v1alpha1.Incident) {
			*inc.Status.Investigation = *partialIncident(k).Status.Investigation
			inc.Status.Investigation.Decision.Missing = []string{"E99"}
		}},
		{"action ID is not the playbook's", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Decision.ActionID = "other.action" }},
		{"unknown decision kind", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Decision.Kind = "delete" }},
		{"failed condition not in the playbook", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.Decision = &v1alpha1.DecisionRecord{Kind: "query", QueryID: "queue.enqueue_rate", FailedCondition: "nope"}
		}},
		{"control character in the hypothesis", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.Decision.Hypothesis = "x\nNext step: y"
		}},
		{"control character in a timeline message", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.Timeline[0].Message = "x\ny"
		}},
		{"number in the hypothesis", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Decision.Hypothesis = "scale to 9 workers" }},
		{"evidence without a window", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Window = nil }},
		{"complete without a decision", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Decision = nil }},
		{"complete without a playbook", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Playbook = nil }},
		{"condition no longer holds but the decision stays action", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.Evidence[5].Value = "0.1"
		}},
		{"query decision flipped to action", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.Evidence[6].Value = "100"
		}},
		{"query ID changed to another catalogue query", func(inc *v1alpha1.Incident) {
			*inc.Status.Investigation = *partialIncident(k).Status.Investigation
			inc.Status.Investigation.Decision.QueryID = "queue.enqueue_rate"
		}},
		{"hypothesis text changed", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.Decision.Hypothesis = "The database is the cause."
		}},
		{"available without observedAt", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Evidence[0].ObservedAt = nil }},
		{"unknown outcome", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Outcome = "Done" }},
		{"unknown timeline state", func(inc *v1alpha1.Incident) { inc.Status.Investigation.TimelineState = "Lost" }},
		{"unavailable timeline with events", func(inc *v1alpha1.Incident) {
			inc.Status.Investigation.TimelineState = v1alpha1.TimelineUnavailable
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inc := storedIncident(k)
			tt.change(inc)
			b, err := Brief(inc, k)
			if err == nil {
				if _, err = brief.Render(b); err == nil {
					t.Fatal("tampered record was rendered")
				}
			}
		})
	}
}

// A record that is consistent with its evidence renders even when the
// decision is not the action.
func TestBriefConsistentQueryDecisionRenders(t *testing.T) {
	k := knowledge(t)
	inc := storedIncident(k)
	inc.Status.Investigation.Evidence[6].Value = "100"
	inc.Status.Investigation.Decision = &v1alpha1.DecisionRecord{
		Kind: "query", QueryID: "database.pool_connections_by_client", FailedCondition: "database.connection_wait_p95",
		Hypothesis: "Workers are waiting for database connections; adding workers would add contention.",
	}
	out := renderBrief(t, inc, k)
	mustContain(t, out, "Next step: Read: Database pool connections by client")
	mustNotContain(t, out, "SetDeploymentReplicas")
}

// loadIncident reads a synthetic stored Incident from testdata/incidents and
// fills in the revisions of the test knowledge, which change whenever it does.
func loadIncident(t *testing.T, name string, k *Knowledge) *v1alpha1.Incident {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "incidents", name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var inc v1alpha1.Incident
	if err := yaml.UnmarshalStrict(raw, &inc); err != nil {
		t.Fatal(err)
	}
	inv := inc.Status.Investigation
	if inv.Playbook != nil {
		inv.Playbook.Revision = k.Playbooks[0].Revision
	}
	inv.CatalogRevision = k.Catalog.Revision()
	return &inc
}

// ruleBased is the brief without its assessment section: what the rule-based
// investigation alone prints.
func ruleBased(t *testing.T, inc *v1alpha1.Incident, k *Knowledge) string {
	t.Helper()
	plain := inc.DeepCopy()
	plain.Status.Investigation.Advice = nil
	return renderBrief(t, plain, k)
}

func TestBriefShowsTheAssessment(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "advised-b", k)
	out := renderBrief(t, inc, k)
	checkGolden(t, "advised-b", out)
	mustContain(t, out,
		"\nModel assessment (qwen-27b; not verified, may be wrong):\n"+
			"- The reporting client holds most pool connections, so workers wait for one. [E7, E9, E10]\n"+
			"- worker-2 holds few connections, so the wait is not its doing. [E9]\n\n",
		"- Database pool connections by client: reporting 41, worker-2 5 connections [E9] (read because the playbook asked)\n",
		"- Database connections in use: 46 connections (09:51:00–10:06:00 UTC) [E10] (requested by the model)\n",
		"- E11 worker.busy_workers: error (timeout) (requested by the model)\n",
	)
	// The decision is the stored one, whatever the model said.
	mustContain(t, out, "Next step: Read: Database pool connections by client (query database.pool_connections_by_client).")
	mustNotContain(t, out, "Proposed change")
}

// The assessment is added to the brief; nothing else of it changes.
func TestBriefAssessmentLeavesTheRestUntouched(t *testing.T) {
	k := knowledge(t)
	for _, tt := range []struct {
		name string
		inc  *v1alpha1.Incident
		kn   *Knowledge
	}{
		{"scenario B", loadIncident(t, "advised-b", k), k},
		{"no procedure", loadIncident(t, "advised-noprocedure", k), k},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plain := ruleBased(t, tt.inc, tt.kn)
			advised := renderBrief(t, tt.inc, tt.kn)
			for _, section := range []string{"Impact:", "Hypothesis:", "Next step:", "Procedure:"} {
				if got, want := sectionOf(advised, section), sectionOf(plain, section); got != want {
					t.Errorf("%s changed:\n%s\nwas\n%s", section, got, want)
				}
			}
		})
	}
}

func sectionOf(out, name string) string {
	_, rest, _ := strings.Cut(out, name)
	line, _, _ := strings.Cut(rest, "\n")
	return line
}

func TestBriefNoProcedureWithAssessment(t *testing.T) {
	k := knowledge(t)
	out := renderBrief(t, loadIncident(t, "advised-noprocedure", k), k)
	checkGolden(t, "advised-noprocedure", out)
	mustContain(t, out,
		"Impact: No procedure matches this alert, so its impact has not been assessed.\n",
		"- Ready worker replicas: 2 replicas (09:51:00–10:06:00 UTC) [E1] (requested by the model)\n",
		"- The workers are saturated, which fits a backlog but not a full disk. [E1, E2]\n",
		"Procedure: no matching procedure.\n", "Next step: none.")
}

func TestBriefAssessmentThatCouldNotBeMade(t *testing.T) {
	k := knowledge(t)
	for _, tt := range []struct {
		name   string
		change func(a *v1alpha1.Advice)
		want   string
	}{
		{"failed", func(a *v1alpha1.Advice) {
			a.State, a.ErrorClass, a.Hypotheses = v1alpha1.AdviceFailed, "timeout", nil
			a.Reads = a.Reads[:1]
			a.Reads[0] = v1alpha1.EvidenceRecord{ID: "E9", QueryID: "database.pool_connections_by_client", Source: "prometheus", State: "error",
				Unit: "connections", ErrorClass: "unreachable", RequestedBy: "playbook"}
		}, "Model assessment: not available (timeout).\n"},
		{"rejected", func(a *v1alpha1.Advice) { a.State, a.Hypotheses, a.Dropped = v1alpha1.AdviceRejected, nil, 2 },
			"Model assessment: not available (the answer failed the checks).\n"},
		{"nothing measured", func(a *v1alpha1.Advice) { a.State, a.Hypotheses, a.Reads = v1alpha1.AdviceNoEvidence, nil, nil },
			"Model assessment: not available (nothing could be measured).\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inc := loadIncident(t, "advised-b", k)
			tt.change(inc.Status.Investigation.Advice)
			out := renderBrief(t, inc, k)
			if tt.name == "failed" {
				checkGolden(t, "advice-failed", out)
				// The playbook's read failed and no model answered: the brief is
				// today's plus that one failed record.
				mustContain(t, out, "- E9 database.pool_connections_by_client: error (unreachable) (read because the playbook asked)\n")
			}
			mustContain(t, out, tt.want)
			if tt.name == "failed" {
				mustNotContain(t, out, "E10", "E11")
			}
		})
	}
}

// The stored assessment cites stored records, not current knowledge, so a
// changed playbook leaves it as it is.
func TestBriefAssessmentSurvivesARevisionMismatch(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "advised-b", k)
	changed := variant(t, func(queries, pb string) (string, string) {
		return queries, strings.Replace(pb, "threshold: 50", "threshold: 60", 1)
	})
	out := renderBrief(t, inc, changed)
	checkGolden(t, "advised-mismatch", out)
	mustContain(t, out, "Notice: the procedure changed after this incident was investigated",
		"Model assessment (qwen-27b; not verified, may be wrong):\n")
}

// Tampered assessments: the rule-based brief prints as it would without the
// advice, followed by the withheld line, and the records read for the
// assessment are not shown.
// The stored limit and the check's limit are one number.
func TestCitationLimitsAgree(t *testing.T) {
	if advisor.MaxCitations != v1alpha1.MaxAdviceCitations {
		t.Errorf("advisor.MaxCitations = %d, v1alpha1.MaxAdviceCitations = %d", advisor.MaxCitations, v1alpha1.MaxAdviceCitations)
	}
}

func TestBriefWithholdsATamperedAssessment(t *testing.T) {
	k := knowledge(t)
	tests := []struct {
		name   string
		change func(a *v1alpha1.Advice)
	}{
		{"a number in a hypothesis", func(a *v1alpha1.Advice) { a.Hypotheses[0].Text = "The reporting client holds 100 connections." }},
		{"unknown evidence ID", func(a *v1alpha1.Advice) { a.Hypotheses[0].Evidence = []string{"E99"} }},
		{"a fourth hypothesis", func(a *v1alpha1.Advice) {
			a.Hypotheses = append(a.Hypotheses, a.Hypotheses[0], a.Hypotheses[0])
		}},
		{"complete without hypotheses", func(a *v1alpha1.Advice) { a.Hypotheses = nil }},
		{"a read reusing an ID of the investigation", func(a *v1alpha1.Advice) { a.Reads[1].ID = "E1" }},
		{"two reads sharing an ID", func(a *v1alpha1.Advice) { a.Reads[1].ID = "E9" }},
		{"a hypothesis citing an unavailable read", func(a *v1alpha1.Advice) { a.Hypotheses[0].Evidence = []string{"E11"} }},
		{"a hypothesis naming a record it does not cite", func(a *v1alpha1.Advice) { a.Hypotheses[1].Text = "E10 shows it." }},
		{"a control character in a hypothesis", func(a *v1alpha1.Advice) { a.Hypotheses[0].Text = "x\nNext step: y" }},
		{"unknown state", func(a *v1alpha1.Advice) { a.State = "Done" }},
		{"unknown requester", func(a *v1alpha1.Advice) { a.Reads[1].RequestedBy = "operator" }},
		{"no requester", func(a *v1alpha1.Advice) { a.Reads[1].RequestedBy = "" }},
		{"a row label with a newline", func(a *v1alpha1.Advice) { a.Reads[0].Rows[0].Label = "report\ning" }},
		{"a model name with a control character", func(a *v1alpha1.Advice) { a.Model = "qwen\n27b" }},
		{"a unit with a control character", func(a *v1alpha1.Advice) { a.Reads[1].Unit = "ms\nNext step: x" }},
		{"a bell in a unit", func(a *v1alpha1.Advice) { a.Reads[2].Unit = "a\x07" }},
		{"a query ID with a control character", func(a *v1alpha1.Advice) { a.Reads[1].QueryID = "x\ny" }},
		{"an ID with a control character", func(a *v1alpha1.Advice) { a.Reads[1].ID = "E10\n"; a.Hypotheses[0].Evidence = []string{"E7", "E9"} }},
		{"a query ID the catalogue lacks", func(a *v1alpha1.Advice) { a.Reads[1].QueryID = "disk.used_42" }},
		{"complete without a model name", func(a *v1alpha1.Advice) { a.Model = "" }},
		{"a failure class that is not an advice class", func(a *v1alpha1.Advice) {
			a.State, a.ErrorClass, a.Hypotheses = v1alpha1.AdviceFailed, "not_attempted", nil
		}},
		{"a model name of 129 characters", func(a *v1alpha1.Advice) { a.Model = strings.Repeat("m", 129) }},
		{"hypotheses on a rejected assessment", func(a *v1alpha1.Advice) { a.State = v1alpha1.AdviceRejected }},
		{"an unknown error class", func(a *v1alpha1.Advice) {
			a.State, a.ErrorClass, a.Hypotheses = v1alpha1.AdviceFailed, "boom\nx", nil
		}},
		{"a hypothesis citing a record twice", func(a *v1alpha1.Advice) {
			a.Hypotheses[0].Evidence = append(a.Hypotheses[0].Evidence, a.Hypotheses[0].Evidence[0])
		}},
		// The fixture has fewer records: the cap itself is tested in advisor.
		{"a hypothesis citing 17 records", func(a *v1alpha1.Advice) {
			a.Hypotheses[0].Evidence = nil
			for i := range v1alpha1.MaxAdviceCitations + 1 {
				a.Hypotheses[0].Evidence = append(a.Hypotheses[0].Evidence, "E"+strconv.Itoa(i+1))
			}
		}},
		{"too many reads", func(a *v1alpha1.Advice) {
			for i := 0; i < v1alpha1.MaxAdviceReads; i++ {
				r := a.Reads[1]
				r.ID = "E" + strconv.Itoa(20+i)
				a.Reads = append(a.Reads, r)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inc := loadIncident(t, "advised-b", k)
			tt.change(inc.Status.Investigation.Advice)
			out := renderBrief(t, inc, k)
			plain := ruleBased(t, inc, k)
			want := strings.Replace(plain, "\n\nMissing evidence:", "\n\nModel assessment: withheld (the stored record failed its checks).\n\nMissing evidence:", 1)
			if out != want {
				t.Errorf("brief is not the rule-based one plus the withheld line:\n--- got ---\n%s\n--- want ---\n%s", out, want)
			}
		})
	}
	t.Run("golden", func(t *testing.T) {
		inc := loadIncident(t, "advised-b", k)
		inc.Status.Investigation.Advice.Hypotheses[0].Text = "The reporting client holds 100 connections."
		checkGolden(t, "advised-tampered", renderBrief(t, inc, k))
	})
}

// A hypothesis may name a row label that holds digits; the same text with a
// number of its own is withheld.
func TestBriefAssessmentMayNameARowLabel(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "advised-b", k)
	if out := renderBrief(t, inc, k); !strings.Contains(out, "- worker-2 holds few connections") {
		t.Errorf("a hypothesis naming worker-2 was withheld:\n%s", out)
	}
	inc.Status.Investigation.Advice.Hypotheses[1].Text = "worker-2 holds 5 connections."
	if out := renderBrief(t, inc, k); !strings.Contains(out, "withheld") {
		t.Errorf("a number was shown:\n%s", out)
	}
}

// A tampered record of the investigation itself is still refused, with or
// without an assessment: the assessment never makes it acceptable.
func TestBriefAssessmentDoesNotRescueATamperedDecision(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "advised-b", k)
	inc.Status.Investigation.Evidence[6].Value = "10" // the condition now holds
	if _, err := Brief(inc, k); err == nil {
		t.Error("a decision that does not follow from the evidence was accepted")
	}
}

// A record written before advice existed has none: no line, no change.
func TestBriefWithoutAdviceHasNoAssessmentLine(t *testing.T) {
	k := knowledge(t)
	for _, inc := range []*v1alpha1.Incident{storedIncident(k), noProcedureIncident(), noTargetIncident()} {
		mustNotContain(t, renderBrief(t, inc, k), "Model assessment", "requested by", "read because")
	}
}

// An advice record on an investigation that never ran the model's steps
// (NoTarget) is not shown.
func TestBriefIgnoresAdviceOnNoTarget(t *testing.T) {
	k := knowledge(t)
	inc := noTargetIncident()
	inc.Status.Investigation.Advice = loadIncident(t, "advised-b", k).Status.Investigation.Advice
	mustNotContain(t, renderBrief(t, inc, k), "Model assessment")
}
