package advisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/meal/olorin/internal/evidence"
)

// Exchange is one recorded call: the request body as sent and the response
// body as received. It holds no address and no header.
type Exchange struct {
	Scenario       string          `json:"scenario"`
	Step           string          `json:"step"` // StepReads or StepHypotheses
	PromptRevision string          `json:"promptRevision"`
	Request        json.RawMessage `json:"request"`
	Response       json.RawMessage `json:"response"`
}

// scenario is a stored investigation to build requests from. Results holds,
// for every unread query, the record a read of it yields; step two is built
// from the results of whatever the model chose.
type scenario struct {
	Alert struct {
		Name        string `json:"name"`
		Service     string `json:"service"`
		Environment string `json:"environment"`
	} `json:"alert"`
	Decision   string                    `json:"decision"`
	Evidence   []scenarioRecord          `json:"evidence"`
	Unread     []scenarioQuery           `json:"unread"`
	MaxReads   int                       `json:"maxReads"`
	Hypothesis string                    `json:"hypothesis"`
	Results    map[string]scenarioRecord `json:"results"`
}

type scenarioQuery struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

// scenarioRecord is one evidence record. ID, QueryID and Description are
// set in Evidence and left out in Results, where the key names the query.
type scenarioRecord struct {
	ID          string         `json:"id"`
	QueryID     string         `json:"queryID"`
	Description string         `json:"description"`
	State       evidence.State `json:"state"`
	Value       float64        `json:"value"`
	Rows        []struct {
		Label string  `json:"label"`
		Value float64 `json:"value"`
	} `json:"rows"`
	Truncated  bool   `json:"truncated"`
	Unit       string `json:"unit"`
	ErrorClass string `json:"errorClass"`
}

func (r scenarioRecord) check() error {
	switch r.State {
	case evidence.StateAvailable, evidence.StateMissing:
		if r.ErrorClass != "" {
			return fmt.Errorf("a %s record has an error class", r.State)
		}
	case evidence.StateError:
		if !evidence.IsClass(r.ErrorClass) {
			return fmt.Errorf("error class %q is not one of the evidence classes", r.ErrorClass)
		}
	default:
		return fmt.Errorf("unknown state %q", r.State)
	}
	if len(r.Rows) > 0 && (r.State != evidence.StateAvailable || r.Value != 0 || len(r.Rows) > evidence.MaxRows) {
		return fmt.Errorf("rows need an available record without a value and at most %d of them", evidence.MaxRows)
	}
	for _, row := range r.Rows {
		if !evidence.ValidLabel(row.Label) {
			return fmt.Errorf("row label %q is not a valid label", row.Label)
		}
	}
	if r.Unit == "" {
		return errors.New("no unit")
	}
	return nil
}

func (r scenarioRecord) evidence(id, queryID string) evidence.Evidence {
	e := evidence.Evidence{ID: id, QueryID: queryID, State: r.State, Value: r.Value, Truncated: r.Truncated,
		Unit: r.Unit, ErrorClass: r.ErrorClass}
	for _, row := range r.Rows {
		e.Rows = append(e.Rows, evidence.Row{Label: row.Label, Value: row.Value})
	}
	return e
}

func loadScenario(path string) (*scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var s scenario
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: data after the scenario", path)
	}
	if err := s.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &s, nil
}

func (s *scenario) check() error {
	if s.MaxReads < 1 {
		return errors.New("maxReads must be at least 1")
	}
	ids := map[string]bool{}
	for _, r := range s.Evidence {
		if r.ID == "" || r.QueryID == "" || r.Description == "" || ids[r.ID] {
			return fmt.Errorf("evidence record %q needs a unique id, a queryID and a description", r.ID)
		}
		ids[r.ID] = true
		if err := r.check(); err != nil {
			return fmt.Errorf("evidence %s: %w", r.ID, err)
		}
	}
	for _, q := range s.Unread {
		r, ok := s.Results[q.ID]
		if !ok || q.Description == "" {
			return fmt.Errorf("unread %q needs a description and a result", q.ID)
		}
		if r.ID != "" || r.QueryID != "" || r.Description != "" {
			return fmt.Errorf("result %s: id, queryID and description come from the read", q.ID)
		}
		if err := r.check(); err != nil {
			return fmt.Errorf("result %s: %w", q.ID, err)
		}
	}
	if len(s.Results) != len(s.Unread) {
		return errors.New("results must hold exactly one record per unread query")
	}
	return nil
}

func (s *scenario) input() Input {
	desc := map[string]string{}
	in := Input{
		Alert:      Alert{Name: s.Alert.Name, Service: s.Alert.Service, Environment: s.Alert.Environment},
		Decision:   s.Decision,
		Describe:   func(id string) string { return desc[id] },
		MaxReads:   s.MaxReads,
		Hypothesis: s.Hypothesis,
	}
	for _, r := range s.Evidence {
		desc[r.QueryID] = r.Description
		in.Evidence = append(in.Evidence, r.evidence(r.ID, r.QueryID))
	}
	for _, q := range s.Unread {
		desc[q.ID] = q.Description
		in.Unread = append(in.Unread, evidence.Query{ID: q.ID, Description: q.Description})
	}
	return in
}

// addReads appends to in.Evidence the records the reads of the given queries
// yield, numbered with NextID in the order given.
func (s *scenario) addReads(in *Input, reads []string) {
	for _, id := range reads {
		in.Evidence = append(in.Evidence, s.Results[id].evidence(NextID(in.Evidence), id))
	}
}

// Capture runs both steps for every scenario file (*.json, in name order) in
// scenarioDir against c and writes each call as <scenario>.<step>.json into
// outDir. Step two gets the scenario's evidence plus the results of the reads
// the model chose, numbered with NextID in the model's order; it is skipped
// when no record is available. Capture checks every scenario before the first
// call and stops at the first failed call; a failed call writes no file.
// For each scenario and step it writes one line to report: the reads chosen,
// the hypotheses kept and dropped, or why a step was skipped. The server's
// address is never written.
func Capture(ctx context.Context, c *Client, scenarioDir, outDir string, report io.Writer) error {
	paths, err := filepath.Glob(filepath.Join(scenarioDir, "*.json"))
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return fmt.Errorf("no scenario files in %s", scenarioDir)
	}
	sort.Strings(paths)
	scenarios := make([]*scenario, len(paths))
	for i, p := range paths {
		if scenarios[i], err = loadScenario(p); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	for i, s := range scenarios {
		name := strings.TrimSuffix(filepath.Base(paths[i]), ".json")
		in := s.input()
		reads, ex, aerr := c.chooseReads(ctx, in)
		if aerr != nil {
			return fmt.Errorf("%s: step %s: %w", name, StepReads, aerr)
		}
		if ex == nil {
			_, _ = fmt.Fprintf(report, "%s %s: skipped, nothing is unread\n", name, StepReads)
		} else {
			if err := write(outDir, name, StepReads, ex); err != nil {
				return err
			}
			chose := "none"
			if len(reads) > 0 {
				chose = strings.Join(reads, ", ")
			}
			_, _ = fmt.Fprintf(report, "%s %s: chose %s\n", name, StepReads, chose)
		}
		for _, id := range reads {
			in.Evidence = append(in.Evidence, s.Results[id].evidence(NextID(in.Evidence), id))
		}
		kept, dropped, ex, aerr := c.explain(ctx, in)
		if aerr != nil {
			return fmt.Errorf("%s: step %s: %w", name, StepHypotheses, aerr)
		}
		if ex == nil {
			_, _ = fmt.Fprintf(report, "%s %s: skipped, no record is available\n", name, StepHypotheses)
			continue
		}
		if err := write(outDir, name, StepHypotheses, ex); err != nil {
			return err
		}
		note := ""
		if len(kept) == 0 {
			note = " (every hypothesis failed the checks)"
		}
		_, _ = fmt.Fprintf(report, "%s %s: kept %d, dropped %d%s\n", name, StepHypotheses, len(kept), dropped, note)
	}
	return nil
}

func write(dir, name, step string, ex *exchange) error {
	b, err := json.MarshalIndent(Exchange{
		Scenario: name, Step: step, PromptRevision: PromptRevision(),
		Request: ex.request, Response: ex.response,
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name+"."+step+".json"), append(b, '\n'), 0o644)
}
