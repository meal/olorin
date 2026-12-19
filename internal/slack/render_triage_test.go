package slack

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/investigate"
)

// triagedOnly is the crash-looping workload without a procedure as the
// investigation controller alone leaves it: triage, no logs, no assessment.
func triagedOnly(t *testing.T, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	inc := loadIncident(t, "triage-crashloop", k)
	inv := inc.Status.Investigation
	inv.Advice, inv.Triage.Logs, inv.Run, inv.Request = nil, nil, 0, ""
	return inc
}

// actionWithTriage is scenario A, which proposes an action, with the triage
// and the log excerpts of the crash-looping workload.
func actionWithTriage(t *testing.T, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	inc := scenarioA(t, k)
	inc.Status.Investigation.Triage = loadIncident(t, "triage-crashloop", k).Status.Investigation.Triage
	return inc
}

// fullest is an incident whose brief has every part a message can show: a
// notice (the procedure changed since), findings, facts, the playbook's
// hypothesis, an agent's assessment that rules explanations out, missing
// evidence and a next step. It also holds log excerpts and a second run,
// which a message does not show.
func fullest(t *testing.T, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	inc := loadIncident(t, "advised-b", k)
	inc.Name = "inc-f"
	crash := loadIncident(t, "triage-crashloop", k).Status.Investigation
	inv := inc.Status.Investigation
	inv.Playbook.Revision = "sha256:000000000000" // not the one on disk
	inv.Triage, inv.Run = crash.Triage, 2
	adv := inv.Advice
	adv.Mode, adv.Rounds = v1alpha1.AdviceModeAgent, 3
	adv.Hypotheses = []v1alpha1.AdviceHypothesis{
		{Text: "The new version cannot reach its database and exits at start.", Evidence: []string{"T4", "T8", "L1"}, Confidence: "high"},
		{Text: "The reporting client holds most pool connections.", Evidence: []string{"E9"}, Confidence: "low"},
	}
	adv.RuledOut = []v1alpha1.AdviceHypothesis{
		{Text: "The containers are not running out of memory, since none was terminated for it.", Evidence: []string{"T5"}},
	}
	return inc
}

// logText is what the fixture's log excerpts hold; none of it may reach a
// message.
var logText = []string{
	"panic", "dial tcp", "connection refused", "starting worker version", "10.0.0.7", "demo-worker-7d9f-abc", "sidecar",
	"Log excerpts", "untrusted", "lines read", "could not be read", "120×", "L2",
}

func TestRenderFindings(t *testing.T) {
	k := knowledge(t)
	m := render(t, triagedOnly(t, k), k)
	checkMessage(t, m)
	objects := textObjects(t, m)
	want := "Workload findings:\n" +
		"- Containers are restarting in a crash loop. [T4, T3]\n" +
		"- Fewer replicas are ready than desired. [T1, T2]\n" +
		"- A rollout started during the evidence window. [T8, T7]\n" +
		"- This alert has fired for this service before. [T12]"
	if got := objects[2]["text"]; got != want {
		t.Errorf("the section after the impact is\n%s\nwant\n%s", got, want)
	}
	if got := objects[3]["text"]; got != "Facts: none" {
		t.Errorf("the findings are not followed by the facts: %q", got)
	}
	// The triage table stays in the brief: no record, no measured value.
	text := allText(t, m)
	for _, s := range []string{"triage.", "CrashLoopBackOff", "14 restarts", "438", "T13", "T9", "Pods waiting", "olorin:incidents"} {
		if strings.Contains(text, s) {
			t.Errorf("message contains %q:\n%s", s, text)
		}
	}
}

func TestRenderAgentAssessment(t *testing.T) {
	k := knowledge(t)
	m := render(t, loadIncident(t, "triage-crashloop", k), k)
	checkMessage(t, m)
	want := "Model assessment by the agent (qwen-27b; not verified, may be wrong):\n" +
		"- The new version cannot reach its database and exits at start. [T4, T8, L1] (confidence: medium)\n" +
		"- The worker that still runs is saturated. [E1, E2] (confidence: low)\n" +
		"Ruled out by the evidence, according to the model:\n" +
		"- The containers are not running out of memory, since none was terminated for it. [T5]"
	found := false
	for _, o := range textObjects(t, m) {
		found = found || o["text"] == want
	}
	if !found {
		t.Errorf("no section is\n%s\nin\n%s", want, allText(t, m))
	}
	// Neither the second run nor the number of rounds is shown.
	if text := allText(t, m); strings.Contains(text, "Investigation:") || strings.Contains(text, "rounds") {
		t.Errorf("message shows the run or the rounds:\n%s", text)
	}
}

// A message never holds log text, whatever else it shows, and never more
// than nine blocks.
func TestRenderNeverShowsLogText(t *testing.T) {
	k := knowledge(t)
	for name, inc := range map[string]*v1alpha1.Incident{
		"agent":   loadIncident(t, "triage-crashloop", k),
		"action":  actionWithTriage(t, k),
		"fullest": fullest(t, k),
	} {
		t.Run(name, func(t *testing.T) {
			b := briefOf(t, inc, k)
			if len(b.Logs) != 2 || len(b.Logs[0].Patterns) != 2 {
				t.Fatalf("the brief holds no log excerpts: %+v", b.Logs)
			}
			m := Render(inc, b)
			checkMessage(t, m)
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range logText {
				if strings.Contains(string(raw), s) {
					t.Errorf("message contains %q:\n%s", s, allText(t, m))
				}
			}
			if n := len(m.Blocks); n > maxLayout {
				t.Errorf("message has %d blocks, the layout allows %d", n, maxLayout)
			}
		})
	}
}

// Every combination of the optional parts fits the layout. When all are
// present the findings give up their own section and lead the facts.
func TestRenderNeverExceedsNineBlocks(t *testing.T) {
	k := knowledge(t)
	inc := fullest(t, k)
	full := briefOf(t, inc, k)
	if full.Notice == "" || len(full.Findings) == 0 || len(full.Hypotheses) == 0 || full.Assessment == nil ||
		len(full.Assessment.RuledOut) == 0 || len(full.MissingEvidence) == 0 || len(full.Logs) == 0 || full.Run != 2 {
		t.Fatalf("the fullest record did not build the fullest brief: %+v", full)
	}
	most := 0
	for mask := range 1 << 5 {
		b := full
		if mask&1 == 0 {
			b.Notice = ""
		}
		if mask&2 == 0 {
			b.Findings = nil
		}
		if mask&4 == 0 {
			b.Hypotheses = nil
		}
		if mask&8 == 0 {
			b.Assessment = nil
		}
		if mask&16 == 0 {
			b.MissingEvidence = nil
		}
		if err := brief.Validate(b); err != nil {
			t.Fatalf("combination %05b: %v", mask, err)
		}
		m := Render(inc, b)
		checkMessage(t, m)
		most = max(most, len(m.Blocks))
		if n := len(m.Blocks); n > maxLayout {
			t.Errorf("combination %05b has %d blocks", mask, n)
		}
		text := allText(t, m)
		if shows := strings.Contains(text, "Workload findings:\n- Containers are restarting in a crash loop. [T4, T3]\n"); shows != (mask&2 != 0) {
			t.Errorf("combination %05b: findings shown is %v", mask, shows)
		}
		for _, part := range []string{"Impact: ", "Facts:", "Next step: ", "Full brief: olorin brief inc-f"} {
			if !strings.Contains(text, part) {
				t.Errorf("combination %05b lacks %q", mask, part)
			}
		}
	}
	if most != maxLayout {
		t.Errorf("the largest message has %d blocks, want %d", most, maxLayout)
	}

	// All parts present: one section holds the findings, then the facts.
	m := Render(inc, full)
	var joined string
	for _, o := range textObjects(t, m) {
		if text := o["text"].(string); strings.HasPrefix(text, "Workload findings:\n") {
			joined = text
		}
	}
	if !strings.Contains(joined, "[T12]\nFacts:\n- Oldest message age: 240 s") {
		t.Errorf("the findings do not lead the facts in one section:\n%s", joined)
	}
	// With one part fewer they have a section of their own.
	b := full
	b.Notice = ""
	for _, o := range textObjects(t, Render(inc, b)) {
		if text := o["text"].(string); strings.HasPrefix(text, "Workload findings:\n") && strings.Contains(text, "Facts:") {
			t.Errorf("the findings share a section although there is room:\n%s", text)
		}
	}
}

// When the joined section is too long it is the facts that are cut: the
// findings come first.
func TestRenderLargestWithFindings(t *testing.T) {
	k := knowledge(t)
	inc := largestIncident(t, k)
	inv := inc.Status.Investigation
	inv.Triage = loadIncident(t, "triage-crashloop", k).Status.Investigation.Triage
	adv := inv.Advice
	adv.Mode, adv.Rounds = v1alpha1.AdviceModeAgent, v1alpha1.MaxAgentRounds
	for id := 33 + v1alpha1.MaxAdviceReads; id < 33+v1alpha1.MaxAgentReads; id++ {
		r := adv.Reads[0]
		r.ID = "E" + strconv.Itoa(id)
		adv.Reads = append(adv.Reads, r)
	}
	cites := []string{"E1", "E33", "T1", "T2", "T3", "T4", "T5", "T6", "T7", "T8", "T11", "T12", "L1", "E2", "E3", "E4"}
	for i := range adv.Hypotheses {
		adv.Hypotheses[i].Confidence, adv.Hypotheses[i].Evidence = "medium", cites
	}
	for range 3 {
		adv.RuledOut = append(adv.RuledOut, v1alpha1.AdviceHypothesis{Text: strings.Repeat("é", v1alpha1.MaxAdviceText), Evidence: cites})
	}
	// One of the investigation's own records failed, so evidence is missing.
	inv.Evidence[31] = v1alpha1.EvidenceRecord{ID: "E32", QueryID: inv.Evidence[31].QueryID, Source: "prometheus", State: "error", Unit: "connections", ErrorClass: "timeout"}
	inv.Decision.Missing = []string{"E32"}

	b := briefOf(t, inc, k)
	if b.Assessment == nil || len(b.Assessment.RuledOut) != 3 || len(b.Findings) != 4 || b.Notice == "" || len(b.MissingEvidence) != 1 {
		t.Fatalf("the largest record did not build the largest brief: %+v", b.Assessment)
	}
	m := Render(inc, b)
	checkMessage(t, m)
	if n := len(m.Blocks); n != maxLayout {
		t.Errorf("message has %d blocks, want %d", n, maxLayout)
	}
	cut := 0
	for _, o := range textObjects(t, m)[1:] {
		text := o["text"].(string)
		if !strings.HasSuffix(text, CutSuffix) {
			continue
		}
		cut++
		if !strings.HasPrefix(text, "Workload findings:\n") || !strings.Contains(text, "[T12]\nFacts:\n- Database pool connections by client: ") {
			t.Errorf("the cut section does not start with the whole findings: %.200q", text)
		}
	}
	if cut != 1 {
		t.Errorf("%d sections were cut, want 1 (the findings and facts)", cut)
	}
	text := allText(t, m)
	if !strings.Contains(text, brief.RuledOutHeading) || strings.Count(text, "(confidence: medium)") != 3 {
		t.Errorf("the assessment is not whole:\n%s", text)
	}
}

// Text of the model in an agent's assessment is cleaned like the rest.
func TestRenderHostileAgentText(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "triage-crashloop", k)
	b := briefOf(t, inc, k)
	b.Assessment.Hypotheses[0].Text = hostile
	b.Assessment.RuledOut[0].Text = hostile + "\u202e"
	b.Assessment.Model = hostile
	// Constructed: a finding's sentence is fixed text, so a hostile one
	// cannot come through investigate.Brief.
	b.Findings[0].Text = hostile
	m := Render(inc, b)
	checkMessage(t, m)
	text := allText(t, m)
	if n := strings.Count(text, shown); n != 4 {
		t.Errorf("the hostile string is shown %d times, want 4:\n%s", n, text)
	}
	if strings.Contains(text, "\u202e") {
		t.Error("a bidi control character reached the message")
	}
}
