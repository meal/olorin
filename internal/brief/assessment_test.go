package brief

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/meal/olorin/internal/evidence"
)

var update = flag.Bool("update", false, "rewrite golden files")

// advised is the worker-capacity brief with two records read for the
// assessment: a table the playbook asked for and a read the model asked for
// that failed. The assessment is set by each test.
func advised(t *testing.T, a *Assessment) Brief {
	t.Helper()
	f := load(t, "worker-capacity")
	b := f.brief()
	table := tableEvidence(false)
	table.RequestedBy = RequestedByPlaybook
	failed := evidence.Evidence{
		ID: "E10", Source: "prometheus", QueryID: "database.connection_wait_p95", Unit: "ms",
		Start: table.Start, End: table.End, State: evidence.StateError, ErrorClass: evidence.ClassTimeout,
		Link: "prometheus:database.connection_wait_p95", RequestedBy: RequestedByModel,
	}
	b.Evidence = append(b.Evidence, table, failed)
	b.Facts = append(b.Facts, Fact{Label: Describe(f.cat, table.QueryID), EvidenceRefs: []string{table.ID}})
	b.MissingEvidence = append(b.MissingEvidence, failed.ID)
	b.Assessment = a
	return b
}

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "assessment", name+".txt")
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

func TestRenderAssessment(t *testing.T) {
	tests := []struct {
		name string
		a    *Assessment
		want string // the assessment section, between the hypothesis and the missing evidence
	}{
		{"hypotheses", &Assessment{Model: "qwen-27b", Hypotheses: []Hypothesis{
			{Text: "The reporting client holds most pool connections, so workers wait for one.", EvidenceRefs: []string{"E8", "E9", "E7"}},
			{Text: "worker-2 is the largest client.", EvidenceRefs: []string{"E9"}},
		}}, "Model assessment (qwen-27b; not verified, may be wrong):\n" +
			"- The reporting client holds most pool connections, so workers wait for one. [E8, E9, E7]\n" +
			"- worker-2 is the largest client. [E9]\n"},
		{"failed", &Assessment{Unavailable: evidence.ClassTimeout}, "Model assessment: not available (timeout).\n"},
		{"rejected", &Assessment{Unavailable: AssessmentRejected}, "Model assessment: not available (the answer failed the checks).\n"},
		{"noevidence", &Assessment{Unavailable: AssessmentNoEvidence}, "Model assessment: not available (nothing could be measured).\n"},
		{"withheld", &Assessment{Withheld: true}, "Model assessment: withheld (the stored record failed its checks).\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := render(t, advised(t, tt.a))
			checkGolden(t, tt.name, out)
			if !strings.Contains(out, "\n\n"+tt.want+"\nMissing evidence:") {
				t.Errorf("assessment section is not\n%q\nin\n%s", tt.want, out)
			}
		})
	}
}

// Records read for the assessment say who asked, in the facts, the evidence
// list and the list of unavailable evidence, and a failed one does not stop
// the action from being proposed.
func TestRenderMarksRecordsReadForTheAssessment(t *testing.T) {
	out := render(t, advised(t, nil))
	for _, want := range []string{
		"worker-2 31, api 0.5 connections [E9] (read because the playbook asked)\n",
		"- E10 database.connection_wait_p95: error (timeout) (requested by the model)\n",
		"prometheus:database.connection_wait_p95 (requested by the model)\n",
		"Proposed change:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	mustNotContain(t, out, "Model assessment")
}

func TestValidateAssessment(t *testing.T) {
	ok := Hypothesis{Text: "The reporting client holds most pool connections.", EvidenceRefs: []string{"E9"}}
	with := func(h Hypothesis) *Assessment { return &Assessment{Model: "m", Hypotheses: []Hypothesis{h}} }
	tests := []struct {
		name string
		a    *Assessment
		edit func(b *Brief)
	}{
		{"a number", with(Hypothesis{Text: "About 31 connections.", EvidenceRefs: []string{"E9"}}), nil},
		{"the value of a cited record is still a number", with(Hypothesis{Text: "Holds 0.5 of them.", EvidenceRefs: []string{"E9"}}), nil},
		{"a digit glued to a letter", with(Hypothesis{Text: "It waits 3x longer.", EvidenceRefs: []string{"E9"}}), nil},
		{"a control character", with(Hypothesis{Text: "x\nNext step: y", EvidenceRefs: []string{"E9"}}), nil},
		{"unknown evidence", with(Hypothesis{Text: ok.Text, EvidenceRefs: []string{"E99"}}), nil},
		{"unavailable evidence", with(Hypothesis{Text: ok.Text, EvidenceRefs: []string{"E10"}}), nil},
		{"no evidence", with(Hypothesis{Text: ok.Text}), nil},
		{"a control character in the model name", &Assessment{Model: "m\nx", Hypotheses: []Hypothesis{ok}}, nil},
		{"a control character in the reason", &Assessment{Unavailable: "x\ny"}, nil},
		{"unknown requester", nil, func(b *Brief) { b.Evidence[len(b.Evidence)-1].RequestedBy = "operator" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := advised(t, tt.a)
			if tt.edit != nil {
				tt.edit(&b)
			}
			if err := Validate(b); err == nil {
				t.Errorf("accepted:\n%s", render2(b))
			}
		})
	}
	t.Run("accepts the same text without the defect", func(t *testing.T) {
		if err := Validate(advised(t, with(ok))); err != nil {
			t.Error(err)
		}
		// A row label with a digit is not a number.
		h := Hypothesis{Text: "worker-2 holds the most.", EvidenceRefs: []string{"E9"}}
		if err := Validate(advised(t, with(h))); err != nil {
			t.Error(err)
		}
	})
}

func render2(b Brief) string { out, _ := Render(b); return out }

// A read made for the assessment that failed is not a reason to refuse an
// action, but one of the investigation's own records still is.
func TestAdviceReadsDoNotGuardTheAction(t *testing.T) {
	b := advised(t, nil)
	if err := Validate(b); err != nil {
		t.Fatalf("failed advice read blocked the action: %v", err)
	}
	b.Evidence[0].State = evidence.StateMissing
	if err := Validate(b); err == nil {
		t.Error("an unavailable record of the investigation did not block the action")
	}
}

// The refusal to propose an action names the investigation's own missing
// record, never a failed read made for the assessment.
func TestActionRefusalListsOnlyOwnMissingRecords(t *testing.T) {
	b := advised(t, nil)
	b.MissingEvidence = append([]string{"E4"}, b.MissingEvidence...)
	b.Evidence[3].State = evidence.StateMissing
	b.Facts = slices.DeleteFunc(b.Facts, func(f Fact) bool { return f.EvidenceRefs[0] == "E4" })
	err := Validate(b)
	if err == nil || !strings.Contains(err.Error(), "E4") || strings.Contains(err.Error(), "E10") {
		t.Errorf("error = %v", err)
	}
}
