package advisor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

const recordingDir = "../../testdata/advisor/recordings"

func loadRecordingsT(t *testing.T) []Exchange {
	t.Helper()
	rec, err := LoadRecordings(recordingDir)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// recordedReads returns the reads a step-one recording chose, "" if the
// scenario has no step-one recording.
func recordedReads(t *testing.T, rec []Exchange, scenario string) []string {
	t.Helper()
	for _, ex := range rec {
		if ex.Scenario == scenario && ex.Step == StepReads {
			r, err := parseExchange(ex)
			if err != nil {
				t.Fatal(err)
			}
			return r.answerIDs
		}
	}
	return nil
}

// normalise drops the fields a re-capture may legitimately change (the model
// and its reasoning effort) and returns the rest in a canonical form.
func normalise(t *testing.T, body []byte) any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "model")
	delete(m, "reasoning_effort")
	return m
}

func TestRecordings(t *testing.T) {
	rec := loadRecordingsT(t)
	// The agent's recordings, once a real model has made them, are checked
	// against their scenarios as a whole; the two steps' one by one.
	checkAgentRecordings(t, scenarioDir, recordingDir, rec)
	twoStep := slices.DeleteFunc(slices.Clone(rec), func(ex Exchange) bool { return ex.Step != StepReads && ex.Step != StepHypotheses })
	if len(twoStep) != 8 {
		t.Fatalf("%d two-step recordings, want 8 (four scenarios, two steps)", len(twoStep))
	}
	for _, ex := range twoStep {
		t.Run(ex.Scenario+"."+ex.Step, func(t *testing.T) {
			if ex.PromptRevision != PromptRevision() {
				t.Fatalf("recorded with prompt revision %s, the code builds %s: the prompts or the schemas changed; "+
					"re-run the capture (demo advisor-capture) and commit the new recordings",
					ex.PromptRevision, PromptRevision())
			}
			s, err := loadScenario(filepath.Join(scenarioDir, ex.Scenario+".json"))
			if err != nil {
				t.Fatal(err)
			}
			in := s.input()
			if ex.Step == StepHypotheses {
				s.addReads(&in, recordedReads(t, rec, ex.Scenario))
			}
			var want []byte
			if ex.Step == StepReads {
				want, err = readsRequest("", "", in)
			} else {
				want, err = hypothesesRequest("", "", in)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, want := normalise(t, ex.Request), normalise(t, want); !reflect.DeepEqual(got, want) {
				g, _ := json.MarshalIndent(got, "", " ")
				w, _ := json.MarshalIndent(want, "", " ")
				t.Errorf("the recorded request differs from the one built today from %s.json:\nrecorded:\n%s\nbuilt:\n%s",
					ex.Scenario, g, w)
			}

			// The recorded answer goes through the client's own parsing and checks.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(ex.Response)
			}))
			defer srv.Close()
			c := &Client{URL: srv.URL, Model: "m"}
			if ex.Step == StepReads {
				reads, aerr := c.ChooseReads(context.Background(), in)
				if aerr != nil {
					t.Fatalf("ChooseReads: %v", aerr)
				}
				if !slices.Equal(reads, recordedReads(t, rec, ex.Scenario)) {
					t.Errorf("ChooseReads = %v, recorded %v", reads, recordedReads(t, rec, ex.Scenario))
				}
				return
			}
			kept, _, aerr := c.Explain(context.Background(), in)
			if aerr != nil {
				t.Fatalf("Explain: %v", aerr)
			}
			if len(kept) == 0 {
				t.Error("every recorded hypothesis fails the checks; step two keeps none")
			}
		})
	}
}

func TestEveryScenarioIsRecorded(t *testing.T) {
	for _, m := range missingRecordings(t, scenarioDir, loadRecordingsT(t)) {
		t.Errorf("scenario %s", m)
	}
}

// missingRecordings lists, as "<scenario> has no <step> recording", the
// calls the scenarios in dir lead to that rec does not hold. A scenario
// without an agent block needs both of the two steps. One with an agent
// block needs the agent's conclusion and, when it has a question, the
// answer, and neither of the two steps: the agent assesses instead of them,
// and a second recording of a step under the same decision could not be
// loaded.
func missingRecordings(t *testing.T, dir string, rec []Exchange) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("scenarios: %v, %v", paths, err)
	}
	var missing []string
	for _, p := range paths {
		name := filepath.Base(p[:len(p)-len(".json")])
		s, err := loadScenario(p)
		if err != nil {
			t.Fatal(err)
		}
		steps := []string{StepReads, StepHypotheses}
		if s.Agent != nil {
			steps = []string{StepConclude}
			if s.Question != "" {
				steps = append(steps, StepAnswer)
			}
		}
		for _, step := range steps {
			if !slices.ContainsFunc(rec, func(e Exchange) bool { return e.Scenario == name && e.Step == step }) {
				missing = append(missing, name+" has no "+step+" recording")
			}
		}
	}
	return missing
}
