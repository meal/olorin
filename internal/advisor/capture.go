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
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/meal/olorin/internal/evidence"
)

// Exchange is one recorded call: the request body as sent and the response
// body as received. It holds no address and no header.
type Exchange struct {
	Scenario       string          `json:"scenario"`
	Step           string          `json:"step"` // StepReads, StepHypotheses or one of the agent's steps
	PromptRevision string          `json:"promptRevision"`
	Request        json.RawMessage `json:"request"`
	Response       json.RawMessage `json:"response"`
}

// scenario is a stored investigation to build requests from. Results holds,
// for every unread query, the record a read of it yields; step two is built
// from the results of whatever the model chose. With an Agent block the
// agent's calls are captured instead of the two steps, from the same records
// and what triage adds: its records (Triage), its findings and its log
// excerpts. MaxReads is then not used: the agent block has its own.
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

	Triage   []scenarioRecord  `json:"triage,omitempty"`
	Findings []scenarioFinding `json:"findings,omitempty"`
	Logs     []scenarioLog     `json:"logs,omitempty"`
	Agent    *scenarioAgent    `json:"agent,omitempty"`
	// Question is put to the model after the agent has concluded.
	Question string `json:"question,omitempty"`
}

// scenarioAgent is the agent's configuration: the rounds and the reads in
// total it may use, and whether it is shown the log excerpts.
type scenarioAgent struct {
	MaxRounds int  `json:"maxRounds"`
	MaxReads  int  `json:"maxReads"`
	Logs      bool `json:"logs"`
}

type scenarioFinding struct {
	Text     string   `json:"text"`
	Evidence []string `json:"evidence"`
}

type scenarioLog struct {
	ID        string `json:"id"`
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Previous  bool   `json:"previous"`
	Lines     int    `json:"lines"`
	Patterns  []struct {
		Count  int    `json:"count"`
		Sample string `json:"sample"`
	} `json:"patterns"`
}

// The bounds of an agent block (the configuration's), and how the agent's
// loop is run: at most maxOffered unread entries are offered in a round and
// at most maxRoundReads may be chosen in one.
const (
	maxAgentRounds = 6
	maxAgentReads  = 12
	maxOffered     = 32
	maxRoundReads  = 3
	maxLogExcerpts = 2
	maxLogPatterns = 5
)

var (
	triageID  = regexp.MustCompile(`^T[1-9][0-9]*$`)
	excerptID = regexp.MustCompile(`^L[1-9][0-9]*$`)
)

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
	return s.checkAgent(ids)
}

// checkAgent checks what only the agent's capture reads. ids holds the IDs
// of the evidence records.
func (s *scenario) checkAgent(ids map[string]bool) error {
	a := s.Agent
	if a == nil {
		if len(s.Triage) > 0 || len(s.Findings) > 0 || len(s.Logs) > 0 || s.Question != "" {
			return errors.New("triage, findings, logs and question need an agent block")
		}
		return nil
	}
	if a.MaxRounds < 1 || a.MaxRounds > maxAgentRounds || a.MaxReads < 1 || a.MaxReads > maxAgentReads {
		return fmt.Errorf("agent needs maxRounds of 1 to %d and maxReads of 1 to %d", maxAgentRounds, maxAgentReads)
	}
	for _, r := range s.Triage {
		if !triageID.MatchString(r.ID) || r.QueryID == "" || r.Description == "" || ids[r.ID] {
			return fmt.Errorf("triage record %q needs a unique id T<n>, a queryID and a description", r.ID)
		}
		ids[r.ID] = true
		if err := r.check(); err != nil {
			return fmt.Errorf("triage %s: %w", r.ID, err)
		}
	}
	for i, f := range s.Findings {
		if strings.TrimSpace(f.Text) == "" || len(f.Evidence) == 0 {
			return fmt.Errorf("finding %d needs a text and the records it follows from", i+1)
		}
		for _, id := range f.Evidence {
			if !triageID.MatchString(id) || !ids[id] {
				return fmt.Errorf("finding %d cites %q, which is not a triage record of the scenario", i+1, id)
			}
		}
	}
	if len(s.Logs) > maxLogExcerpts {
		return fmt.Errorf("%d log excerpts, at most %d allowed", len(s.Logs), maxLogExcerpts)
	}
	for _, l := range s.Logs {
		if !excerptID.MatchString(l.ID) || ids[l.ID] || l.Pod == "" || l.Container == "" || l.Lines < 1 {
			return fmt.Errorf("log excerpt %q needs a unique id L<n>, a pod, a container and the lines read", l.ID)
		}
		ids[l.ID] = true
		if len(l.Patterns) == 0 || len(l.Patterns) > maxLogPatterns {
			return fmt.Errorf("log excerpt %s needs 1 to %d patterns", l.ID, maxLogPatterns)
		}
		for _, p := range l.Patterns {
			if p.Count < 1 || strings.TrimSpace(p.Sample) == "" || len(p.Sample) > maxLogSample {
				return fmt.Errorf("log excerpt %s: a pattern needs a count and a sample of at most %d bytes", l.ID, maxLogSample)
			}
		}
	}
	if s.Question != "" && CleanQuestion(s.Question) == "" {
		return errors.New("nothing is left of the question once it is cleaned")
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

// agentInput is what the agent's first request is built from: the scenario's
// records, then the triage records, the findings and, when the agent block
// allows it, the log excerpts. MaxReads and Round are set per call.
func (s *scenario) agentInput() AgentInput {
	base := s.input()
	in := AgentInput{Input: base, MaxRounds: s.Agent.MaxRounds}
	desc := map[string]string{}
	in.Describe = func(id string) string {
		if d, ok := desc[id]; ok {
			return d
		}
		return base.Describe(id)
	}
	for _, r := range s.Triage {
		desc[r.QueryID] = r.Description
		in.Evidence = append(in.Evidence, r.evidence(r.ID, r.QueryID))
	}
	for _, f := range s.Findings {
		in.Findings = append(in.Findings, Finding{Text: f.Text, Evidence: append([]string(nil), f.Evidence...)})
	}
	if s.Agent.Logs {
		for _, l := range s.Logs {
			e := LogExcerpt{ID: l.ID, Pod: l.Pod, Container: l.Container, Previous: l.Previous, Lines: l.Lines}
			for _, p := range l.Patterns {
				e.Patterns = append(e.Patterns, LogPattern{Count: p.Count, Sample: p.Sample})
			}
			in.Logs = append(in.Logs, e)
		}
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

// Capture runs every scenario file (*.json, in name order) in scenarioDir
// against c and writes each call as one file into outDir. A scenario without
// an agent block gets the two steps, <scenario>.<step>.json: step two gets
// the scenario's evidence plus the results of the reads the model chose,
// numbered with NextID in the model's order, and is skipped when no record is
// available. A scenario with an agent block gets the agent's calls instead
// (captureAgent) and neither of the two steps, as an incident is assessed by
// the agent instead of the two steps when the agent is enabled. So the
// recordings of an agent scenario can be kept in one directory with those of
// a two-step scenario that has the same decision line (every incident
// without a playbook has "none"): LoadRecordings refuses two recordings of
// one step under one decision.
//
// Capture checks every scenario before the first call and stops at the first
// failed call; a failed call writes no file. For each scenario and step it
// writes one line to report: the reads chosen, the hypotheses kept and
// dropped, or why a step was skipped. The server's address is never written.
//
// Capture writes every file anew and removes none. Capture into a new, empty
// directory and copy from it what is to be committed: capturing into a
// directory of committed recordings rewrites the two-step files of every
// scenario without an agent block, which must stay as they are, and leaves
// behind the files of rounds the agent no longer takes. To record the agent's
// calls only, use CaptureAgent.
func Capture(ctx context.Context, c *Client, scenarioDir, outDir string, report io.Writer) error {
	return capture(ctx, c, scenarioDir, outDir, report, false)
}

// CaptureAgent is Capture for the scenarios with an agent block alone: the
// scenarios without one are checked and then left out, with no call made, no
// file written and no line reported for them. It fails when no scenario has
// an agent block. Like Capture it writes into a new or empty directory; it
// never writes a two-step file.
func CaptureAgent(ctx context.Context, c *Client, scenarioDir, outDir string, report io.Writer) error {
	return capture(ctx, c, scenarioDir, outDir, report, true)
}

func capture(ctx context.Context, c *Client, scenarioDir, outDir string, report io.Writer, agentOnly bool) error {
	paths, err := filepath.Glob(filepath.Join(scenarioDir, "*.json"))
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return fmt.Errorf("no scenario files in %s", scenarioDir)
	}
	sort.Strings(paths)
	scenarios := make([]*scenario, len(paths))
	agents := 0
	for i, p := range paths {
		if scenarios[i], err = loadScenario(p); err != nil {
			return err
		}
		if scenarios[i].Agent != nil {
			agents++
		}
	}
	if agentOnly && agents == 0 {
		return fmt.Errorf("no scenario in %s has an agent block", scenarioDir)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	for i, s := range scenarios {
		name := strings.TrimSuffix(filepath.Base(paths[i]), ".json")
		switch {
		case s.Agent != nil:
			err = captureAgent(ctx, c, s, name, outDir, report)
		case !agentOnly:
			err = captureTwoSteps(ctx, c, s, name, outDir, report)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// captureTwoSteps runs the two steps for one scenario and writes its calls:
// <scenario>.reads.json and <scenario>.hypotheses.json.
func captureTwoSteps(ctx context.Context, c *Client, s *scenario, name, outDir string, report io.Writer) error {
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
	s.addReads(&in, reads)
	kept, dropped, ex, aerr := c.explain(ctx, in)
	if aerr != nil {
		return fmt.Errorf("%s: step %s: %w", name, StepHypotheses, aerr)
	}
	if ex == nil {
		_, _ = fmt.Fprintf(report, "%s %s: skipped, no record is available\n", name, StepHypotheses)
		return nil
	}
	if err := write(outDir, name, StepHypotheses, ex); err != nil {
		return err
	}
	note := ""
	if len(kept) == 0 {
		note = " (every hypothesis failed the checks)"
	}
	_, _ = fmt.Fprintf(report, "%s %s: kept %d, dropped %d%s\n", name, StepHypotheses, len(kept), dropped, note)
	return nil
}

// captureAgent runs the agent for one scenario the way the advice controller
// does and writes its calls: <scenario>.plan-<round>.json for every round,
// <scenario>.conclude.json and, when the scenario has a question,
// <scenario>.answer.json. A round offers the first maxOffered unread entries
// and lets the model choose min(maxRoundReads, reads left) of them; the
// results of its choice are added, numbered with NextID in its order, and
// shown in the next round. The rounds end when the model is done or chooses
// nothing, nothing is unread, the reads are used up or the last round is
// over. The conclusion is skipped when no record is available; the question
// is asked over the same records either way.
func captureAgent(ctx context.Context, c *Client, s *scenario, name, outDir string, report io.Writer) error {
	in := s.agentInput()
	unread := in.Unread
	left := s.Agent.MaxReads
	for round := 1; round <= s.Agent.MaxRounds && left > 0 && len(unread) > 0; round++ {
		step := fmt.Sprintf("%s-%d", StepPlan, round)
		in.Round, in.MaxReads = round, min(maxRoundReads, left)
		in.Unread = unread[:min(len(unread), maxOffered)]
		reads, done, ex, aerr := c.plan(ctx, in)
		if aerr != nil {
			return fmt.Errorf("%s: step %s: %w", name, step, aerr)
		}
		if err := writeAgent(outDir, name, step, StepPlan, ex); err != nil {
			return err
		}
		chose, then := "none", "wants another round"
		if len(reads) > 0 {
			chose = strings.Join(reads, ", ")
		}
		if done {
			then = "done"
		}
		_, _ = fmt.Fprintf(report, "%s %s: chose %s, %s\n", name, step, chose, then)
		s.addReads(&in.Input, reads)
		unread = slices.DeleteFunc(slices.Clone(unread), func(q evidence.Query) bool { return slices.Contains(reads, q.ID) })
		left -= len(reads)
		if done {
			break
		}
	}
	in.Round, in.MaxReads, in.Unread = 0, 0, nil

	out, ex, aerr := c.conclude(ctx, in)
	switch {
	case aerr != nil:
		return fmt.Errorf("%s: step %s: %w", name, StepConclude, aerr)
	case ex == nil:
		_, _ = fmt.Fprintf(report, "%s %s: skipped, no record is available\n", name, StepConclude)
	default:
		if err := writeAgent(outDir, name, StepConclude, StepConclude, ex); err != nil {
			return err
		}
		note := ""
		if len(out.Hypotheses) == 0 {
			note = " (every hypothesis failed the checks)"
		}
		_, _ = fmt.Fprintf(report, "%s %s: kept %d, ruled out %d, dropped %d%s\n", name, StepConclude,
			len(out.Hypotheses), len(out.RuledOut), out.Dropped, note)
	}
	if s.Question == "" {
		return nil
	}
	a, ex, aerr := c.answer(ctx, in, s.Question)
	if aerr != nil {
		return fmt.Errorf("%s: step %s: %w", name, StepAnswer, aerr)
	}
	if err := writeAgent(outDir, name, StepAnswer, StepAnswer, ex); err != nil {
		return err
	}
	cites := "nothing"
	if len(a.Evidence) > 0 {
		cites = strings.Join(a.Evidence, ", ")
	}
	_, _ = fmt.Fprintf(report, "%s %s: answered, citing %s\n", name, StepAnswer, cites)
	return nil
}

func write(dir, name, step string, ex *exchange) error {
	return writeExchange(dir, name+"."+step+".json", Exchange{
		Scenario: name, Step: step, PromptRevision: PromptRevision(),
		Request: ex.request, Response: ex.response,
	})
}

// writeAgent writes one call of the agent as <name>.<file>.json. It carries
// the agent's own prompt revision.
func writeAgent(dir, name, file, step string, ex *exchange) error {
	return writeExchange(dir, name+"."+file+".json", Exchange{
		Scenario: name, Step: step, PromptRevision: AgentPromptRevision(),
		Request: ex.request, Response: ex.response,
	})
}

func writeExchange(dir, file string, ex Exchange) error {
	b, err := json.MarshalIndent(ex, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, file), append(b, '\n'), 0o644)
}
