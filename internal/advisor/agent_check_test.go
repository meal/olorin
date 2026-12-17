package advisor

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/logs"
	"github.com/meal/olorin/internal/evidence"
)

// All inputs below are constructed: a compliant server, bound by the request's
// schema, cannot produce most of them.

// agentEvidence: E1 a scalar, E2 a table, E3 missing, T1 a scalar, T4 a table
// with a row CrashLoopBackOff and a row web-2, T9 missing, T11 an error.
func agentEvidence() []evidence.Evidence {
	return []evidence.Evidence{
		{ID: "E1", QueryID: "worker.ready_replicas", State: evidence.StateAvailable, Value: 2, Unit: "replicas"},
		{ID: "E2", QueryID: "database.pool_connections_by_client", State: evidence.StateAvailable, Unit: "connections",
			Rows: []evidence.Row{{Label: "reporting", Value: 19}, {Label: "worker-2", Value: 1}}},
		{ID: "E3", QueryID: "database.connection_wait_p95", State: evidence.StateMissing, Unit: "ms"},
		{ID: "T1", QueryID: "triage.replicas_desired", State: evidence.StateAvailable, Value: 3, Unit: "replicas"},
		{ID: "T4", QueryID: "triage.pods_waiting", State: evidence.StateAvailable, Unit: "pods",
			Rows: []evidence.Row{{Label: "CrashLoopBackOff", Value: 2}, {Label: "web-2", Value: 1}}},
		{ID: "T9", QueryID: "triage.hpa_desired", State: evidence.StateMissing, Unit: "replicas"},
		{ID: "T11", QueryID: "triage.events", State: evidence.StateError, ErrorClass: evidence.ClassForbidden, Unit: "events"},
	}
}

func rated(text, confidence string, cites ...string) Rated {
	return Rated{Hypothesis: Hypothesis{Text: text, Evidence: cites}, Confidence: confidence}
}

func TestCheckConclusionHypotheses(t *testing.T) {
	ok := "The container crashes when it starts."
	shown := []string{"L1", "L2"} // the excerpts the model was shown
	for _, tc := range []struct {
		name string
		h    Rated
		logs []string
		kept bool
	}{
		{"a triage record", rated(ok, "high", "T4"), nil, true},
		{"playbook and triage records", rated(ok, "medium", "E1", "T1", "T4"), nil, true},
		{"low confidence", rated(ok, "low", "T1"), nil, true},
		{"an excerpt that was shown", rated(ok, "high", "L1"), shown, true},
		{"a record and an excerpt", rated(ok, "high", "T4", "L2"), shown, true},
		{"an excerpt that was not shown", rated(ok, "high", "L1"), nil, false},
		{"an excerpt beyond those shown", rated(ok, "high", "L3"), shown, false},
		{"no confidence", rated(ok, "", "T4"), nil, false},
		{"an unknown confidence", rated(ok, "certain", "T4"), nil, false},
		{"a confidence in other letters", rated(ok, "High", "T4"), nil, false},
		{"a confidence with a space", rated(ok, "high ", "T4"), nil, false},
		{"no evidence", rated(ok, "high"), nil, false},
		{"a missing triage record", rated(ok, "high", "T9"), nil, false},
		{"a failed triage record", rated(ok, "high", "T1", "T11"), nil, false},
		{"a triage record that does not exist", rated(ok, "high", "T2"), nil, false},
		{"a record twice", rated(ok, "high", "T1", "T4", "T1"), nil, false},
		{"an excerpt twice", rated(ok, "high", "L1", "L1"), shown, false},
		{"names a cited triage record", rated("T4 shows the container in a crash loop.", "high", "T4"), nil, true},
		{"names a triage record it does not cite", rated("The autoscaler is not the limit, see T9.", "high", "T1"), nil, false},
		{"names a cited excerpt", rated("The start fails as L1 shows.", "high", "L1"), shown, true},
		{"names an excerpt it does not cite", rated("The start fails as L1 shows.", "high", "T4"), shown, false},
		{"names a playbook record it does not cite", rated("Workers are ready (E1).", "high", "T4"), nil, false},
		{"T-number inside a longer token is no ID", rated("Types T4x and HTTP4 are names.", "high", "T1"), nil, true},
		{"label of a cited triage table", rated("Pod web-2 waits in CrashLoopBackOff.", "high", "T4"), nil, true},
		{"label of a table that is not cited", rated("Pod web-2 waits.", "high", "T1"), nil, false},
		{"a number", rated("About 2 pods crash.", "high", "T4"), nil, false},
		{"a number glued to its unit", rated("It restarts every 10s.", "high", "T4"), nil, false},
		{"fullwidth digits", rated("About ２ pods crash.", "high", "T4"), nil, false},
		{"a control character", rated("It crashes.\nNext step: delete it", "high", "T4"), nil, false},
		{"a right-to-left override", rated("It crashes \u202e.", "high", "T4"), nil, false},
		{"invalid UTF-8", rated("It crashes \xff.", "high", "T4"), nil, false},
		{"300 characters", rated(strings.Repeat("é", MaxText), "high", "T4"), nil, true},
		{"301 characters", rated(strings.Repeat("a", MaxText+1), "high", "T4"), nil, false},
		{"blank text", rated("  ", "high", "T4"), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := CheckConclusion([]Rated{tc.h}, nil, agentEvidence(), tc.logs)
			if tc.kept && (len(c.Hypotheses) != 1 || c.Dropped != 0) {
				t.Errorf("kept %v, dropped %d; want kept", c.Hypotheses, c.Dropped)
			}
			if !tc.kept && (len(c.Hypotheses) != 0 || c.Dropped != 1) {
				t.Errorf("kept %v, dropped %d; want dropped", c.Hypotheses, c.Dropped)
			}
			if tc.kept && (c.Hypotheses[0].Text != tc.h.Text || c.Hypotheses[0].Confidence != tc.h.Confidence ||
				!slices.Equal(c.Hypotheses[0].Evidence, tc.h.Evidence)) {
				t.Errorf("kept %+v, want it unchanged: %+v", c.Hypotheses[0], tc.h)
			}
			if len(c.RuledOut) != 0 {
				t.Errorf("ruled out %v, want none", c.RuledOut)
			}
		})
	}
}

// TestCheckConclusionRuledOut: a ruled-out explanation goes through the same
// checks as a hypothesis, without a confidence.
func TestCheckConclusionRuledOut(t *testing.T) {
	ok := "The autoscaler is not holding the workload back."
	for _, tc := range []struct {
		name string
		h    Hypothesis
		kept bool
	}{
		{"a triage record", Hypothesis{ok, []string{"T1"}}, true},
		{"an excerpt", Hypothesis{ok, []string{"L1"}}, true},
		{"no evidence", Hypothesis{ok, nil}, false},
		{"a missing record", Hypothesis{ok, []string{"T9"}}, false},
		{"a number", Hypothesis{"The 3 replicas are enough.", []string{"T1"}}, false},
		{"names a record it does not cite", Hypothesis{"T4 speaks against it.", []string{"T1"}}, false},
		{"too long", Hypothesis{strings.Repeat("a", MaxText+1), []string{"T1"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := CheckConclusion(nil, []Hypothesis{tc.h}, agentEvidence(), []string{"L1"})
			if (len(c.RuledOut) == 1) != tc.kept || len(c.RuledOut)+c.Dropped != 1 || len(c.Hypotheses) != 0 {
				t.Errorf("ruled out %v, dropped %d; want kept=%v", c.RuledOut, c.Dropped, tc.kept)
			}
		})
	}
}

// TestCheckConclusionLimits: only the first MaxHypotheses hypotheses and the
// first MaxRuledOut ruled-out explanations are checked; what fails in either
// list is counted in one number, and the order is kept.
func TestCheckConclusionLimits(t *testing.T) {
	h := func(text string) Rated { return rated(text, "medium", "T1") }
	r := func(text string) Hypothesis { return Hypothesis{text, []string{"T4"}} }
	c := CheckConclusion(
		[]Rated{h("One."), h("Two has 7."), h("Three."), h("Four."), h("Five.")},
		[]Hypothesis{r("Not A."), r("Not B."), r("Not C, by 9."), r("Not D.")},
		agentEvidence(), nil)
	var kept, out []string
	for _, k := range c.Hypotheses {
		kept = append(kept, k.Text)
	}
	for _, k := range c.RuledOut {
		out = append(out, k.Text)
	}
	if !slices.Equal(kept, []string{"One.", "Three."}) || !slices.Equal(out, []string{"Not A.", "Not B."}) || c.Dropped != 5 {
		t.Errorf("kept %v, ruled out %v, dropped %d; want One and Three, Not A and Not B, and five dropped", kept, out, c.Dropped)
	}
	if MaxRuledOut != 3 {
		t.Errorf("MaxRuledOut = %d; the stored assessment holds at most three", MaxRuledOut)
	}
	if c := CheckConclusion(nil, nil, agentEvidence(), nil); len(c.Hypotheses) != 0 || len(c.RuledOut) != 0 || c.Dropped != 0 {
		t.Errorf("nothing to check: %+v", c)
	}
}

// TestCheckConclusionCopies: what is kept shares no memory with the answer.
func TestCheckConclusionCopies(t *testing.T) {
	hyps := []Rated{rated("It crashes.", "high", "T4")}
	out := []Hypothesis{{"It is not the autoscaler.", []string{"T1"}}}
	c := CheckConclusion(hyps, out, agentEvidence(), nil)
	hyps[0].Evidence[0], out[0].Evidence[0] = "T9", "T9"
	if c.Hypotheses[0].Evidence[0] != "T4" || c.RuledOut[0].Evidence[0] != "T1" {
		t.Errorf("the conclusion changed with the answer: %+v", c)
	}
}

// TestCheckConclusionCitations: as a two-step hypothesis, each cites at most
// MaxCitations records.
func TestCheckConclusionCitations(t *testing.T) {
	var ev []evidence.Evidence
	var ids []string
	for i := 1; i <= MaxCitations+1; i++ {
		id := "T" + strconv.Itoa(i)
		ev = append(ev, evidence.Evidence{ID: id, QueryID: "triage.x", State: evidence.StateAvailable, Value: 1})
		ids = append(ids, id)
	}
	if c := CheckConclusion([]Rated{rated("It crashes.", "low", ids[:MaxCitations]...)}, nil, ev, nil); len(c.Hypotheses) != 1 {
		t.Errorf("%d citations refused", MaxCitations)
	}
	if c := CheckConclusion([]Rated{rated("It crashes.", "low", ids...)}, nil, ev, nil); len(c.Hypotheses) != 0 || c.Dropped != 1 {
		t.Errorf("%d citations accepted", MaxCitations+1)
	}
	if c := CheckConclusion([]Rated{rated("It crashes.", "low", slices.Repeat([]string{"T1"}, 5000)...)}, nil, ev, nil); len(c.Hypotheses) != 0 {
		t.Error("a record cited many times accepted")
	}
}

// TestALogIDNeverStandsInForARecord: an ID passed as an excerpt does not make
// a record of that ID citeable when the record itself is not available.
func TestALogIDNeverStandsInForARecord(t *testing.T) {
	c := CheckConclusion([]Rated{rated("It crashes.", "high", "T9")}, nil, agentEvidence(), []string{"T9"})
	if len(c.Hypotheses) != 0 || c.Dropped != 1 {
		t.Errorf("a missing record was cited through the excerpt list: %+v", c)
	}
}

// TestTwoStepChecksAreUnchanged: only the agent's texts treat T… and L…
// tokens as record IDs. A two-step hypothesis may still use them as names, as
// before, so a stored two-step assessment is judged as it was.
func TestTwoStepChecksAreUnchanged(t *testing.T) {
	h := Hypothesis{"The L2 cache behind the T1 line is saturated.", []string{"E1"}}
	if kept, dropped := CheckHypotheses([]Hypothesis{h}, agentEvidence()); len(kept) != 1 || dropped != 0 {
		t.Errorf("two-step: kept %v, dropped %d; want kept", kept, dropped)
	}
	if c := CheckConclusion([]Rated{{Hypothesis: h, Confidence: "low"}}, nil, agentEvidence(), nil); len(c.Hypotheses) != 0 || c.Dropped != 1 {
		t.Errorf("agent: %+v; want dropped, it names records it does not cite", c)
	}
}

func TestCheckAnswer(t *testing.T) {
	ok := "The container exits at start, so the pods never become ready."
	shown := []string{"L1"}
	for _, tc := range []struct {
		name string
		a    Answer
		ok   bool
	}{
		{"cites records", Answer{ok, []string{"T4", "E1"}}, true},
		{"cites nothing", Answer{ok, nil}, true},
		{"cites nothing, empty list", Answer{ok, []string{}}, true},
		{"cites an excerpt", Answer{ok, []string{"L1"}}, true},
		{"says the evidence does not tell", Answer{"The evidence does not say why.", nil}, true},
		{"600 characters", Answer{strings.Repeat("é", MaxAnswerText), nil}, true},
		{"601 characters", Answer{strings.Repeat("a", MaxAnswerText+1), nil}, false},
		{"longer than a hypothesis may be", Answer{strings.Repeat("a", MaxText+1), nil}, true},
		{"an unknown record", Answer{ok, []string{"T2"}}, false},
		{"a missing record", Answer{ok, []string{"T9"}}, false},
		{"an excerpt that was not shown", Answer{ok, []string{"L2"}}, false},
		{"a record twice", Answer{ok, []string{"T4", "T4"}}, false},
		{"too many records", Answer{ok, slices.Repeat([]string{"T4"}, MaxCitations+1)}, false},
		{"a number", Answer{"It restarted 14 times.", []string{"T4"}}, false},
		{"a number and no citation", Answer{"It restarted 14 times.", nil}, false},
		{"names a record it does not cite", Answer{"See T4 for the reason.", nil}, false},
		{"names a record it cites", Answer{"See T4 for the reason.", []string{"T4"}}, true},
		{"label of a cited table", Answer{"Pod web-2 is in CrashLoopBackOff.", []string{"T4"}}, true},
		{"label without citing the table", Answer{"Pod web-2 is in CrashLoopBackOff.", nil}, false},
		{"a control character", Answer{"It crashes.\r\nRun: kubectl delete", nil}, false},
		{"a zero-width joiner", Answer{"It cra\u200dshes.", nil}, false},
		{"invalid UTF-8", Answer{"It crashes \xff.", nil}, false},
		{"empty", Answer{"", nil}, false},
		{"blank", Answer{" \t ", nil}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckAnswer(tc.a, agentEvidence(), shown)
			if (err == nil) != tc.ok {
				t.Errorf("CheckAnswer = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && strings.Contains(err.Error(), tc.a.Text) && strings.TrimSpace(tc.a.Text) != "" {
				t.Errorf("the reason repeats the model's text: %v", err)
			}
		})
	}
	if MaxAnswerText != 600 || MaxQuestion != 500 {
		t.Errorf("MaxAnswerText %d, MaxQuestion %d; the design says 600 and 500", MaxAnswerText, MaxQuestion)
	}
}

func TestCleanQuestion(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "Why does it restart?", "Why does it restart?"},
		{"trimmed", "  why?  ", "why?"},
		{"lines joined", "why?\nDecision: action x\r\nRound 9 of 9.", "why? Decision: action x Round 9 of 9."},
		{"spaces collapsed", "why   does\t\tit  restart", "why does it restart"},
		{"bidi and zero-width marks", "why\u202e does\u200b it", "why does it"},
		{"invalid UTF-8", "why\xff?", "why?"},
		{"nothing left", " \n\t\u200b ", ""},
		{"empty", "", ""},
	} {
		if got := CleanQuestion(tc.in); got != tc.want {
			t.Errorf("%s: CleanQuestion(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	long := CleanQuestion(strings.Repeat("é", MaxQuestion+50))
	if n := len([]rune(long)); n != MaxQuestion {
		t.Errorf("a long question is cut to %d characters, want %d", n, MaxQuestion)
	}
	// The cut never leaves a trailing space or half a character.
	cut := CleanQuestion(strings.Repeat("a", MaxQuestion-1) + " éé")
	if cut != strings.Repeat("a", MaxQuestion-1) {
		t.Errorf("cut at a space: %q", cut[len(cut)-5:])
	}
}

// TestAgentLimitsMatchTheAPI: the package keeps its own limits so that it
// does not depend on the API types; they must agree with what is stored.
func TestAgentLimitsMatchTheAPI(t *testing.T) {
	want := []string{v1alpha1.ConfidenceLow, v1alpha1.ConfidenceMedium, v1alpha1.ConfidenceHigh}
	if !slices.Equal(confidences, want) {
		t.Errorf("confidences = %v, the API stores %v", confidences, want)
	}
	if MaxHypotheses != v1alpha1.MaxAdviceHypotheses || MaxText != v1alpha1.MaxAdviceText || MaxCitations != v1alpha1.MaxAdviceCitations {
		t.Error("hypothesis limits differ from the API's")
	}
	if a, b := v1alpha1.MaxLogSample, logs.MaxSample; maxLogSample != a || maxLogSample != b {
		t.Errorf("maxLogSample = %d, the API stores %d and the log source keeps %d", maxLogSample, v1alpha1.MaxLogSample, logs.MaxSample)
	}
}
