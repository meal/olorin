package brief

import (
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

func TestStripLabels(t *testing.T) {
	ev := []evidence.Evidence{
		{State: evidence.StateAvailable, Rows: []evidence.Row{{Label: "worker", Value: 1}, {Label: "worker-2", Value: 2}}},
		{State: evidence.StateAvailable, Value: 7}, // not a table: contributes no labels
	}
	got := StripLabels("worker-2 and worker-22 and worker", ev)
	if want := "  and  2 and  "; strings.Join(strings.Fields(got), " ") != strings.Join(strings.Fields(want), " ") {
		t.Errorf("StripLabels = %q, want the labels removed, longest first (%q)", got, want)
	}
	if nums := Numbers(StripLabels("worker-2 holds 31", ev)); len(nums) != 1 || nums[0] != "31" {
		t.Errorf("numbers after stripping = %v, want [31]", nums)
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
