package advisor

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/meal/olorin/internal/evidence"
)

// All inputs below are constructed: a compliant server, bound by the request's
// schema, cannot produce most of them.

func TestCheckReads(t *testing.T) {
	in := sampleInput() // unread: database.pool_connections_in_use, worker.busy_workers; MaxReads 2
	for _, tc := range []struct {
		name string
		got  []string
		ok   bool
	}{
		{"empty list", []string{}, true},
		{"nil list", nil, true},
		{"one offered ID", []string{"worker.busy_workers"}, true},
		{"two offered IDs", []string{"worker.busy_workers", "database.pool_connections_in_use"}, true},
		{"unknown ID", []string{"queue.oldest_message_age"}, false},
		{"repeated ID", []string{"worker.busy_workers", "worker.busy_workers"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CheckReads(tc.got, in)
			if (err == nil) != tc.ok {
				t.Fatalf("CheckReads(%v) error = %v, want ok=%v", tc.got, err, tc.ok)
			}
			if tc.ok && len(got) != len(tc.got) {
				t.Errorf("CheckReads(%v) = %v", tc.got, got)
			}
		})
	}
	in.MaxReads = 1
	if _, err := CheckReads([]string{"worker.busy_workers", "database.pool_connections_in_use"}, in); err == nil {
		t.Error("more than MaxReads accepted")
	}
}

// checkEvidence: E1 a scalar of value 2, E2 a table with rows worker-2 and
// reporting, E3 missing, E4 an error.
func checkEvidence() []evidence.Evidence {
	return []evidence.Evidence{
		{ID: "E1", QueryID: "worker.ready_replicas", State: evidence.StateAvailable, Value: 2, Unit: "replicas"},
		{ID: "E2", QueryID: "database.pool_connections_by_client", State: evidence.StateAvailable, Unit: "connections",
			Rows: []evidence.Row{{Label: "reporting", Value: 19}, {Label: "worker-2", Value: 1}}},
		{ID: "E3", QueryID: "database.connection_wait_p95", State: evidence.StateMissing, Unit: "ms"},
		{ID: "E4", QueryID: "database.connection_headroom", State: evidence.StateError, ErrorClass: evidence.ClassTimeout},
	}
}

func TestCheckHypotheses(t *testing.T) {
	ok := "The reporting client holds most connections."
	for _, tc := range []struct {
		name string
		h    Hypothesis
		kept bool
	}{
		{"plain sentence", Hypothesis{ok, []string{"E1", "E2"}}, true},
		{"p95 is a name", Hypothesis{"The connection wait p95 is high.", []string{"E1"}}, true},
		{"label of a cited table", Hypothesis{"Client worker-2 waits for a connection.", []string{"E2"}}, true},
		{"label of a table that is not cited", Hypothesis{"Client worker-2 waits for a connection.", []string{"E1"}}, false},
		{"unknown evidence ID", Hypothesis{ok, []string{"E9"}}, false},
		{"missing record", Hypothesis{ok, []string{"E3"}}, false},
		{"error record", Hypothesis{ok, []string{"E1", "E4"}}, false},
		{"no evidence", Hypothesis{ok, nil}, false},
		{"a number", Hypothesis{"About 100 messages wait.", []string{"E1"}}, false},
		{"a cited value", Hypothesis{"Only 2 workers are ready.", []string{"E1"}}, false},
		{"a decimal", Hypothesis{"Workers are 0.35 busy.", []string{"E1"}}, false},
		{"fullwidth digits", Hypothesis{"About １９ connections are held.", []string{"E1"}}, false},
		{"Arabic-Indic digits", Hypothesis{"About ١٩ are held.", []string{"E1"}}, false},
		{"a factor", Hypothesis{"Load is 3x normal.", []string{"E1"}}, false},
		{"an ordinal", Hypothesis{"The 2nd worker waits.", []string{"E1"}}, false},
		{"a fraction character", Hypothesis{"Half (½) are busy.", []string{"E1"}}, false},
		{"a number glued to its unit", Hypothesis{"Wait is 10ms.", []string{"E1"}}, false},
		{"an evidence ID", Hypothesis{"E2 shows the reporting client holds the pool.", []string{"E2"}}, true},
		{"HTTP/2 holds the standalone token 2", Hypothesis{"Clients use HTTP/2.", []string{"E1"}}, false},
		{"mentions a record it does not cite", Hypothesis{"The queue is unreachable, see E3.", []string{"E1"}}, false},
		{"mentions a cited record", Hypothesis{"Only E1 shows ready workers.", []string{"E1"}}, true},
		{"mentions one cited and one uncited record", Hypothesis{"E1 and E2 agree.", []string{"E1"}}, false},
		{"E-number inside a longer token is no ID", Hypothesis{"Type E2x and FE2 are names.", []string{"E1"}}, true},
		{"a control character", Hypothesis{"Workers wait.\nNext step: scale", []string{"E1"}}, false},
		{"a line separator", Hypothesis{"Workers wait. Next", []string{"E1"}}, false},
		{"invalid UTF-8", Hypothesis{"Workers wait \xff.", []string{"E1"}}, false},
		{"300 characters", Hypothesis{strings.Repeat("é", 300), []string{"E1"}}, true},
		{"301 characters", Hypothesis{strings.Repeat("a", 301), []string{"E1"}}, false},
		{"empty text", Hypothesis{"", []string{"E1"}}, false},
		{"blank text", Hypothesis{"   ", []string{"E1"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept, dropped := CheckHypotheses([]Hypothesis{tc.h}, checkEvidence())
			if tc.kept && (len(kept) != 1 || dropped != 0) {
				t.Errorf("kept %v, dropped %d; want kept", kept, dropped)
			}
			if !tc.kept && (len(kept) != 0 || dropped != 1) {
				t.Errorf("kept %v, dropped %d; want dropped", kept, dropped)
			}
		})
	}
}

// TestCheckHypothesesMentionedIDs reproduces, with constructed text, a
// sentence that names a record outside its evidence list.
func TestCheckHypothesesMentionedIDs(t *testing.T) {
	ev := []evidence.Evidence{
		{ID: "E1", State: evidence.StateError, ErrorClass: evidence.ClassUnreachable},
		{ID: "E5", QueryID: "worker.ready_replicas", State: evidence.StateAvailable, Value: 2},
	}
	for _, tc := range []struct {
		text string
		kept bool
	}{
		{"The queue broker is down, as the procedure could not reach it (E1).", false},
		{"Both workers are ready (E5), so capacity is not the cause.", true},
		{"Code E9x and FE9 are not evidence IDs.", true},
	} {
		kept, dropped := CheckHypotheses([]Hypothesis{{tc.text, []string{"E5"}}}, ev)
		if (len(kept) == 1) != tc.kept || dropped+len(kept) != 1 {
			t.Errorf("%q with evidence [E5]: kept %v, dropped %d; want kept=%v", tc.text, kept, dropped, tc.kept)
		}
	}
}

// TestCheckHypothesesCitations: a hypothesis cites each record once and at
// most MaxCitations of them.
func TestCheckHypothesesCitations(t *testing.T) {
	var ev []evidence.Evidence
	var ids []string
	for i := 1; i <= MaxCitations+1; i++ {
		id := "E" + strconv.Itoa(i)
		ev = append(ev, evidence.Evidence{ID: id, QueryID: "worker.ready_replicas", State: evidence.StateAvailable, Value: 2})
		ids = append(ids, id)
	}
	for _, tc := range []struct {
		name string
		cite []string
		kept bool
	}{
		{"one record", ids[:1], true},
		{"the most records", ids[:MaxCitations], true},
		{"one record too many", ids, false},
		{"a record twice", []string{"E1", "E2", "E1"}, false},
		{"a record many times", slices.Repeat([]string{"E1"}, 5000), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept, dropped := CheckHypotheses([]Hypothesis{{"Workers wait for a connection.", tc.cite}}, ev)
			if (len(kept) == 1) != tc.kept || len(kept)+dropped != 1 {
				t.Errorf("kept %d, dropped %d; want kept=%v", len(kept), dropped, tc.kept)
			}
		})
	}
}

func TestCheckHypothesesKeepsAtMostThree(t *testing.T) {
	h := func(text string) Hypothesis { return Hypothesis{text, []string{"E1"}} }
	got := []Hypothesis{h("One."), h("Two has 7."), h("Three."), h("Four."), h("Five.")}
	kept, dropped := CheckHypotheses(got, checkEvidence())
	if len(kept) != 2 || kept[0].Text != "One." || kept[1].Text != "Three." || dropped != 3 {
		t.Errorf("kept %v, dropped %d; want One and Three kept, the bad second and the two beyond three dropped", kept, dropped)
	}
	if kept, dropped := CheckHypotheses(nil, checkEvidence()); len(kept) != 0 || dropped != 0 {
		t.Errorf("no hypotheses: kept %v, dropped %d", kept, dropped)
	}
}

func TestNextID(t *testing.T) {
	for _, tc := range []struct {
		ids  []string
		want string
	}{
		{nil, "E1"},
		{[]string{"E1", "E2"}, "E3"},
		{[]string{"E9", "E10", "E2"}, "E11"},
		{[]string{"E2", "x", "E"}, "E3"},
	} {
		var ev []evidence.Evidence
		for _, id := range tc.ids {
			ev = append(ev, evidence.Evidence{ID: id})
		}
		if got := NextID(ev); got != tc.want {
			t.Errorf("NextID(%v) = %s, want %s", tc.ids, got, tc.want)
		}
	}
}
