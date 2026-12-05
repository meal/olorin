package brief

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

const tableQueryID = "database.pool_connections_by_client"

func tableEvidence(truncated bool) evidence.Evidence {
	return evidence.Evidence{
		ID: "E9", Source: "prometheus", QueryID: tableQueryID, Unit: "connections",
		Start: startsAt.Add(-15 * time.Minute), End: receivedAt, ObservedAt: receivedAt.Add(-10 * time.Second),
		State: evidence.StateAvailable, Link: "prometheus:" + tableQueryID,
		Rows:      []evidence.Row{{Label: "worker-2", Value: 31}, {Label: "api", Value: 0.5}},
		Truncated: truncated,
	}
}

func tableBrief(t *testing.T, e evidence.Evidence) Brief {
	t.Helper()
	cat, err := evidence.LoadCatalog(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	return Build(testAlert, nil, nil, playbook.Decision{}, []evidence.Evidence{e}, cat)
}

func TestTableFactGolden(t *testing.T) {
	for _, tc := range []struct {
		truncated bool
		want      string
	}{
		{false, "- Database pool connections by client: worker-2 31, api 0.5 connections [E9]\n"},
		{true, "- Database pool connections by client: worker-2 31, api 0.5 connections (more not shown) [E9]\n"},
	} {
		out := render(t, tableBrief(t, tableEvidence(tc.truncated)))
		if !strings.Contains(out, tc.want) {
			t.Errorf("truncated=%v: facts lack\n%q\nin\n%s", tc.truncated, tc.want, out)
		}
		line := "E9 " + tableQueryID + " available worker-2 31, api 0.5 connections"
		if !strings.Contains(out, line) {
			t.Errorf("truncated=%v: evidence section lacks %q in\n%s", tc.truncated, line, out)
		}
	}
}

func TestBuildNeverUsesATableAsImpact(t *testing.T) {
	f := load(t, "worker-capacity")
	table := tableEvidence(false)
	table.ID = "E9"
	ev := append(append([]evidence.Evidence(nil), f.ev...), table)
	pb := *f.pb
	pb.Impact.Symptom = tableQueryID // constructed: Load refuses such a playbook
	b := Build(testAlert, nil, &pb, playbook.Decision{}, ev, f.cat)
	if len(b.Impact.EvidenceRefs) != 0 {
		t.Errorf("impact refs = %v, want none", b.Impact.EvidenceRefs)
	}
	b = f.brief()
	b.Evidence = append(b.Evidence, table)
	b.Impact.EvidenceRefs = []string{"E2", "E9"}
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "table") {
		t.Errorf("Validate with a table as impact evidence = %v, want an error naming the table", err)
	}
}

func tableOf(labels ...string) []evidence.Evidence {
	e := evidence.Evidence{State: evidence.StateAvailable}
	for _, l := range labels {
		e.Rows = append(e.Rows, evidence.Row{Label: l, Value: 1})
	}
	return []evidence.Evidence{e}
}

func TestStripLabels(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		labels     []string
		want       string // the text after stripping, spaces collapsed
		numbers    []string
	}{
		{"label at start and end", "worker-2 and worker-2", []string{"worker-2"}, "and", nil},
		{"sentence end", "held by worker-2.", []string{"worker-2"}, "held by .", nil},
		{"followed by a comma", "worker-2, api", []string{"worker-2", "api"}, ",", nil},
		{"longer label wins", "worker-2 worker", []string{"worker", "worker-2"}, "", nil},
		{"partial match is not stripped", "worker-22 is busy", []string{"worker-2"}, "worker-22 is busy", []string{"22"}},
		{"digit label inside a number", "11 connections", []string{"1"}, "11 connections", []string{"11"}},
		{"digit label inside a decimal", "5.5 connections", []string{"5"}, "5.5 connections", []string{"5.5"}},
		{"digit label before a decimal point and digit", "5.5", []string{"5"}, "5.5", []string{"5.5"}},
		// A label with no letter is never removed: it would hide a number.
		{"digit label as a token", "client 5 holds 7", []string{"5"}, "client 5 holds 7", []string{"5", "7"}},
		{"label of digits and punctuation", "client 10-2 holds 7", []string{"10-2"}, "client 10-2 holds 7", []string{"10", "2", "7"}},
		{"label of punctuation only", "a - b", []string{"-"}, "a - b", nil},
		{"preceded by a label character", "x-worker-2", []string{"worker-2"}, "x-worker-2", []string{"2"}},
		{"preceded by a dot", "v1.worker-2", []string{"worker-2"}, "v1.worker-2", []string{"2"}},
		{"followed by a slash", "worker-2/x", []string{"worker-2"}, "worker-2/x", []string{"2"}},
		{"followed by a colon", "worker-2:x", []string{"worker-2"}, "worker-2:x", []string{"2"}},
		{"followed by an underscore", "worker-2_x", []string{"worker-2"}, "worker-2_x", nil},
		{"dot then a letter", "worker-2.x", []string{"worker-2"}, "worker-2.x", []string{"2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := StripLabels(tc.text, tableOf(tc.labels...))
			if f := strings.Join(strings.Fields(got), " "); f != tc.want {
				t.Errorf("StripLabels(%q) = %q, want %q", tc.text, f, tc.want)
			}
			if nums := Numbers(got); !slices.Equal(nums, tc.numbers) {
				t.Errorf("Numbers after stripping = %v, want %v", nums, tc.numbers)
			}
		})
	}
	// A record that is not a table contributes no labels.
	plain := []evidence.Evidence{{State: evidence.StateAvailable, Value: 7}}
	if got := StripLabels("worker-2", plain); got != "worker-2" {
		t.Errorf("StripLabels with a scalar record = %q, want the text unchanged", got)
	}
	if got := StripLabels("worker-2", nil); got != "worker-2" {
		t.Errorf("StripLabels without records = %q, want the text unchanged", got)
	}
}

func TestValidateTableNumbers(t *testing.T) {
	check := func(h string, refs ...string) error {
		b := tableBrief(t, tableEvidence(false))
		b.Hypotheses = []Hypothesis{{Text: h, EvidenceRefs: refs}}
		return Validate(b)
	}
	if err := check("worker-2 holds 31 connections", "E9"); err != nil {
		t.Errorf("label digits and a row value of a cited table: %v, want accepted", err)
	}
	if err := check("api holds 0.5 connections", "E9"); err != nil {
		t.Errorf("a fractional row value: %v, want accepted", err)
	}
	for name, h := range map[string]string{
		"a number that is no row value":     "worker-2 holds 32 connections",
		"a label the table does not have":   "worker-3 holds 31 connections",
		"row values without citing a table": "worker-2 holds 31 connections",
	} {
		refs := []string{"E9"}
		if strings.HasPrefix(name, "row values without") {
			refs = nil
		}
		if err := check(h, refs...); err == nil {
			t.Errorf("%s: accepted %q, want rejected", name, h)
		}
	}
}

func TestValidateTableFact(t *testing.T) {
	b := tableBrief(t, tableEvidence(false))
	b.Facts[0].Label = "Pools by client 31"
	if err := Validate(b); err != nil {
		t.Errorf("a fact label quoting a cited row value: %v, want accepted", err)
	}
	b.Facts[0].Label = "Pools by client 32"
	if err := Validate(b); err == nil {
		t.Error("a fact label with an uncited number was accepted")
	}
	b = tableBrief(t, tableEvidence(false))
	b.Evidence[0].Rows[0].Label = "bad\nlabel"
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "control character") {
		t.Errorf("a row label with a newline: %v, want a control-character error", err)
	}
}

func TestValidateRefusesBadRowLabels(t *testing.T) {
	// Constructed: a stored or collected row label outside the label set.
	for _, label := range []string{"a b", "a,b", "a=b", "a(b)", "", strings.Repeat("a", 64), "é", "a;b"} {
		e := tableEvidence(false)
		e.Rows[0].Label = label
		b := tableBrief(t, e)
		if err := Validate(b); err == nil || !strings.Contains(err.Error(), "label") {
			t.Errorf("label %q: Validate = %v, want a label error", label, err)
		}
	}
}

func TestTableZeroValueIsNotCitable(t *testing.T) {
	// The table record's own Value is zero and means nothing; only row values are citable.
	b := tableBrief(t, tableEvidence(false))
	b.Hypotheses = []Hypothesis{{Text: "api holds 0 connections", EvidenceRefs: []string{"E9"}}}
	if err := Validate(b); err == nil {
		t.Error("the number 0 was accepted as a measurement of a table record")
	}
}

// TestFreeOfNumbers: the inputs are constructed; they are the ways a number
// can be written that the ASCII pattern of Numbers does not see.
func TestFreeOfNumbers(t *testing.T) {
	for _, tc := range []struct {
		text string
		free bool
	}{
		{"Workers wait for a connection.", true},
		{"The connection wait p95 is high.", true},
		{"E9 shows the reporting client holds the pool.", true},
		{"Client x86_64 builds.", true},
		{"About 19 connections are held.", false},
		{"Workers are 0.5 busy.", false},
		{"About １９ connections are held.", false}, // fullwidth digits
		{"About ١٩ are held.", false},             // Arabic-Indic digits
		{"Load is 3x normal.", false},
		{"The 2nd worker waits.", false},
		{"Half (½) are busy.", false},
		{"Wait is 10ms.", false},
		{"Roman Ⅻ workers.", false},
		{"Uses HTTP/2 to connect.", false}, // the standalone token 2 is a number
		{"The p95_wait is high.", true},
		{"The wait_p95 is high.", true},
		{"About 1_000 messages wait.", false},
		{"Only 3_workers are ready.", false},
		{"A wait of 10_ is long.", false},
		{"A wait of _5 is long.", false},
	} {
		if got := FreeOfNumbers(tc.text); got != tc.free {
			t.Errorf("FreeOfNumbers(%q) = %v, want %v", tc.text, got, tc.free)
		}
	}
}

// Constructed: two records with one ID. The record printed is the one
// Validate checked, the last.
func TestFactTextShowsTheValidatedRecord(t *testing.T) {
	first, last := tableEvidence(false), tableEvidence(false)
	first.Rows = []evidence.Row{{Label: "worker-2", Value: 7}}
	b := tableBrief(t, first)
	b.Evidence = append(b.Evidence, last)
	if err := Validate(b); err != nil {
		t.Fatal(err)
	}
	want := "Database pool connections by client: worker-2 31, api 0.5 connections [E9]"
	if got := FactText(b, b.Facts[0]); got != want {
		t.Errorf("FactText = %q, want %q", got, want)
	}
	out, err := Render(b)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "- "+want+"\n") {
		t.Errorf("Render does not print the validated record:\n%s", out)
	}
}
