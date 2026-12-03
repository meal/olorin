package brief

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

const (
	catalogPath  = "../../examples/demo/knowledge/queries.yaml"
	playbookPath = "../../examples/demo/knowledge/playbooks/demo.worker-capacity.yaml"
)

var (
	startsAt   = time.Date(2026, 1, 15, 10, 5, 0, 0, time.UTC)
	receivedAt = time.Date(2026, 1, 15, 10, 5, 30, 0, time.UTC)
	testAlert  = Alert{
		Alertname: "OldestMessageAgeHigh", Service: "demo-worker", Environment: "staging-demo",
		Namespace: "staging-demo", Fingerprint: "f00d", Status: "firing",
		StartsAt: startsAt, ReceivedAt: receivedAt,
	}
)

type fixture struct {
	cat *evidence.Catalog
	pb  *playbook.Playbook
	ev  []evidence.Evidence
}

// load gathers real evidence for a scenario; mutate may alter it before the
// decision is taken (used for the "measurement missing" cases).
func load(t *testing.T, scenario string) fixture {
	t.Helper()
	cat, err := evidence.LoadCatalog(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := playbook.Load(playbookPath, cat)
	if err != nil {
		t.Fatal(err)
	}
	link := "testdata/incidents/" + scenario + "/measurements.yaml"
	src, err := evidence.NewFixtureSource("../../"+link, link, cat)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := src.Collect(pb.Evidence, evidence.Window{Start: startsAt.Add(-15 * time.Minute), End: receivedAt})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{cat: cat, pb: pb, ev: ev}
}

func (f fixture) brief() Brief {
	return Build(testAlert, nil, f.pb, playbook.Evaluate(f.pb, f.ev), f.ev, f.cat)
}

func render(t *testing.T, b Brief) string {
	t.Helper()
	out, err := Render(b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func section(t *testing.T, out, name string) string {
	t.Helper()
	_, rest, ok := strings.Cut(out, "\n"+name)
	if !ok {
		t.Fatalf("no %q section in:\n%s", name, out)
	}
	if i := regexp.MustCompile(`\n[A-Z][a-z ]+:`).FindStringIndex(rest); i != nil {
		rest = rest[:i[0]]
	}
	return rest
}

func mustNotContain(t *testing.T, out string, forbidden ...string) {
	t.Helper()
	for _, s := range forbidden {
		if strings.Contains(out, s) {
			t.Errorf("output contains %q:\n%s", s, out)
		}
	}
}

func TestRenderWorkerCapacityContents(t *testing.T) {
	f := load(t, "worker-capacity")
	out := render(t, f.brief())
	for _, want := range []string{
		"Incident: OldestMessageAgeHigh · demo-worker · staging-demo",
		"Messages are waiting to be processed.",
		"from 20 s to 240 s [E2, E1]",
		"Procedure: demo.worker-capacity v1 (" + playbookPath + " @ " + f.pb.Revision + ")",
		"History: No verified precedent.",
		"SetDeploymentReplicas staging-demo/demo-worker 2 → 3",
		"demo.scale-worker",
		"requires approval",
		"Missing evidence: none",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q", want)
		}
	}
	facts := section(t, out, "Facts:")
	evSection := section(t, out, "Evidence:")
	values := []string{"240 s", "20 s", "12 msg/s", "8 msg/s", "2 replicas", "0.97 ratio", "12 ms", "14 connections"}
	for i, e := range f.ev {
		if !strings.Contains(facts, "["+e.ID+"]") {
			t.Errorf("facts lack [%s]", e.ID)
		}
		var line string
		for _, l := range strings.Split(evSection, "\n") {
			if strings.HasPrefix(l, e.ID+" ") {
				line = l
			}
		}
		for _, want := range []string{e.QueryID, "available", values[i], "2026-01-15T09:50:00Z", "2026-01-15T10:05:30Z", e.Link} {
			if !strings.Contains(line, want) {
				t.Errorf("evidence line for %s lacks %q: %q", e.ID, want, line)
			}
		}
	}
}

func TestRenderDBSaturationHasNoScalingProposal(t *testing.T) {
	out := render(t, load(t, "db-saturation").brief())
	next := section(t, out, "Next step:")
	if !strings.Contains(next, "database.pool_connections_by_client") {
		t.Errorf("next step = %q", next)
	}
	mustNotContain(t, out, "SetDeploymentReplicas", "demo.scale-worker", "→")
	if !strings.Contains(out, "Workers are waiting for database connections; adding workers would add contention. [E7]") {
		t.Errorf("hypothesis must cite the connection-wait evidence:\n%s", out)
	}
}

func TestMissingHeadroomNamesTheMeasurement(t *testing.T) {
	for _, state := range []evidence.State{evidence.StateMissing, evidence.StateError} {
		f := load(t, "worker-capacity")
		f.ev[7].State = state
		f.ev[7].Detail = "raw backend exception text"
		out := render(t, f.brief())
		missing := section(t, out, "Missing evidence:")
		if !strings.Contains(missing, "database.connection_headroom") || !strings.Contains(missing, string(state)) {
			t.Errorf("%s: missing section = %q", state, missing)
		}
		if strings.Contains(section(t, out, "Facts:"), "[E8]") {
			t.Errorf("%s: a fact cites unavailable evidence E8", state)
		}
		if next := section(t, out, "Next step:"); !strings.Contains(next, "database.connection_headroom") {
			t.Errorf("%s: next step = %q", state, next)
		}
		mustNotContain(t, out, "SetDeploymentReplicas", "demo.scale-worker", "→", "raw backend exception text")
	}
}

func TestValidateRejectsUnknownEvidenceRef(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Facts = append(b.Facts, Fact{Label: "Invented", EvidenceRefs: []string{"E99"}})
	if _, err := Render(b); err == nil || !strings.Contains(err.Error(), "E99") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRejectsFactOnUnavailableEvidence(t *testing.T) {
	f := load(t, "worker-capacity")
	b := f.brief()
	b.Evidence[7].State = evidence.StateMissing
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "E8") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRejectsNumberNotInEvidence(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Hypotheses = []Hypothesis{{Text: "Queue grew by 37 messages", EvidenceRefs: []string{"E1"}}}
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "37") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateAllowsNumberTakenFromReferencedEvidence(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Hypotheses = []Hypothesis{{Text: "Age reached 240 while p95 stayed low", EvidenceRefs: []string{"E1"}}}
	if err := Validate(b); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateAllowsAttachedDigits(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Facts[6].Label = "DB connection wait p95"
	if err := Validate(b); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRejectsActionWithMissingEvidence(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Evidence[7].State = evidence.StateMissing
	b.Facts = b.Facts[:7]
	b.Hypotheses = nil
	b.MissingEvidence = []string{"E8"}
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "action cannot be proposed") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRejectsHistoryWithoutVerifiedRecord(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.HistoryRefs = []string{"it helped last time"}
	if err := Validate(b); err == nil {
		t.Fatal("history reference was accepted")
	}
}

func TestNoMatchingProcedure(t *testing.T) {
	f := load(t, "worker-capacity")
	b := Build(testAlert, nil, nil, playbook.Decision{}, nil, f.cat)
	out := render(t, b)
	if !strings.Contains(out, "Procedure: no matching procedure.") {
		t.Errorf("output:\n%s", out)
	}
	if next := section(t, out, "Next step:"); !strings.Contains(next, "none") {
		t.Errorf("next step = %q", next)
	}
	mustNotContain(t, out, "SetDeploymentReplicas", "→")
}

func TestTimelineExcludesEventsAfterReceivedAt(t *testing.T) {
	f := load(t, "worker-capacity")
	tl := []Event{
		{T: startsAt.Add(-4 * time.Minute), Kind: "Normal", Object: "job/demo-producer", Message: "burst started"},
		{T: receivedAt.Add(5 * time.Minute), Kind: "Normal", Object: "deployment/demo-worker", Message: "scaled later"},
	}
	out := render(t, Build(testAlert, tl, f.pb, playbook.Evaluate(f.pb, f.ev), f.ev, f.cat))
	if !strings.Contains(section(t, out, "Timeline:"), "10:01 UTC") || !strings.Contains(out, "burst started") {
		t.Errorf("past event missing:\n%s", out)
	}
	mustNotContain(t, out, "scaled later")
}

func TestValidateRejectsActionWhenAnyEvidenceUnavailable(t *testing.T) {
	// An otherwise consistent brief: E8 is missing, no fact or hypothesis
	// cites it, and it is NOT listed under MissingEvidence. Only the action
	// guard can catch this.
	b := load(t, "worker-capacity").brief()
	b.Evidence[7].State = evidence.StateMissing
	b.Facts = b.Facts[:7]
	b.Hypotheses = nil
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "action cannot be proposed") {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderRejectsControlCharacters(t *testing.T) {
	f := load(t, "worker-capacity")
	forged := []Event{{T: startsAt, Kind: "Normal", Object: "job/x",
		Message: "started\n\nNext step: Proposed change: DeleteNamespace prod (approved)."}}
	b := Build(testAlert, forged, f.pb, playbook.Evaluate(f.pb, f.ev), f.ev, f.cat)
	if out, err := Render(b); err == nil || out != "" {
		t.Fatalf("a multi-line timeline message was rendered:\n%s", out)
	}
	b = f.brief()
	b.Alert.Service = "demo\nNext step: x"
	if _, err := Render(b); err == nil {
		t.Fatal("a multi-line alert field was rendered")
	}
}

func TestActionLineDoesNotTakeEnvironmentFromAlert(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Alert.Environment = "production"
	next := section(t, render(t, b), "Next step:")
	if strings.Contains(next, "production") {
		t.Errorf("next step names the alert's environment label: %q", next)
	}
}

func TestTimelineIsMarkedAsUnverifiedText(t *testing.T) {
	f := load(t, "worker-capacity")
	tl := []Event{{T: startsAt, Kind: "Normal", Object: "job/x", Message: "Scaled to 7 replicas"}}
	out := render(t, Build(testAlert, tl, f.pb, playbook.Evaluate(f.pb, f.ev), f.ev, f.cat))
	if !strings.Contains(out, "\nTimeline: recorded event text, not verified against evidence\n") {
		t.Errorf("timeline is not marked as unverified:\n%s", out)
	}
}

func TestNoticeIsTheFirstLine(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Notice = "the procedure changed"
	out := render(t, b)
	if first, _, _ := strings.Cut(out, "\n"); first != "Notice: the procedure changed" {
		t.Errorf("first line = %q", first)
	}
	if !strings.Contains(out, "\nIncident: OldestMessageAgeHigh") {
		t.Errorf("incident line missing:\n%s", out)
	}
}

func TestNoticeIsCheckedForControlCharacters(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.Notice = "changed\nNext step: Proposed change: DeleteNamespace prod"
	if out, err := Render(b); err == nil || out != "" {
		t.Fatalf("a multi-line notice was rendered:\n%s", out)
	}
}

func TestExecutionNoteReplacesTheDefaultPhrase(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	if !strings.Contains(render(t, b), "; replay does not execute it).") {
		t.Fatal("default phrase missing")
	}
	b.ExecutionNote = "Olorin does not execute it"
	out := render(t, b)
	if !strings.Contains(out, "; Olorin does not execute it).") || strings.Contains(out, "replay does not") {
		t.Errorf("output:\n%s", out)
	}
}

func TestWithheldActionNamesOnlyTheID(t *testing.T) {
	b := load(t, "worker-capacity").brief()
	b.NextStep = NextStep{Kind: playbook.StepAction, ID: "demo.scale-worker", Withheld: true}
	out := render(t, b)
	next := section(t, out, "Next step:")
	if !strings.Contains(next, "demo.scale-worker") || !strings.Contains(next, "not shown") {
		t.Errorf("next step = %q", next)
	}
	mustNotContain(t, out, "SetDeploymentReplicas", "→", "Verify within", "requires approval")
}

func TestValidateKeepsActionGuardsForWithheldAction(t *testing.T) {
	withheld := func() Brief {
		b := load(t, "worker-capacity").brief()
		b.NextStep = NextStep{Kind: playbook.StepAction, ID: "demo.scale-worker", Withheld: true}
		return b
	}
	b := withheld()
	b.Evidence[7].State = evidence.StateMissing
	b.Facts = b.Facts[:7]
	b.Hypotheses = nil
	b.MissingEvidence = []string{"E8"}
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "action cannot be proposed") {
		t.Errorf("missing evidence: err = %v", err)
	}
	b = withheld()
	b.NextStep.ID = ""
	if err := Validate(b); err == nil {
		t.Error("a withheld action without an ID was accepted")
	}
	b = withheld()
	b.NextStep.Action = &playbook.Action{ID: "demo.scale-worker"}
	if err := Validate(b); err == nil {
		t.Error("a withheld action that carries a typed action was accepted")
	}
	b = withheld()
	b.NextStep.Verify = &playbook.Verify{Within: "5m"}
	if err := Validate(b); err == nil {
		t.Error("a withheld action that carries a verification list was accepted")
	}
}

func TestErrorClassOfALiveReadIsShownButFixtureErrorTextIsNot(t *testing.T) {
	f := load(t, "worker-capacity")
	f.ev[7].State = evidence.StateError
	f.ev[7].Detail = "raw backend exception text"
	f.ev[7].ErrorClass = evidence.ClassTimeout
	out := render(t, f.brief())
	if !strings.Contains(out, "- E8 database.connection_headroom: error (timeout)\n") {
		t.Errorf("missing section lacks the class:\n%s", out)
	}
	if !strings.Contains(section(t, out, "Evidence:"), "E8 database.connection_headroom error (timeout) window ") {
		t.Errorf("evidence line lacks the class:\n%s", out)
	}
	mustNotContain(t, out, "raw backend exception text")
	f.ev[7].ErrorClass = "x\ny"
	if _, err := Render(f.brief()); err == nil {
		t.Error("an error class with a newline was rendered")
	}
}
