package advisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// LoadRecordings reads every *.json file of dir, in name order, as an Exchange
// written by Capture. It fails on a file it cannot read or that is not a
// complete exchange, on two exchanges answering the same request (the same
// step and decision; for a step of the agent also the same alert name and
// round), and on a directory without recordings.
func LoadRecordings(dir string) ([]Exchange, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no recordings in %s", dir)
	}
	sort.Strings(paths)
	seen := map[string]string{}
	var out []Exchange
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		var ex Exchange
		if err := dec.Decode(&ex); err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parse %s: data after the recording", p)
		}
		parsed, err := parseExchange(ex)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		key := parsed.key()
		if prev, ok := seen[key]; ok {
			if parsed.agent() {
				return nil, fmt.Errorf("%s and %s answer the same request (%s)", prev, p, parsed.requestInfo)
			}
			return nil, fmt.Errorf("%s and %s answer the same step and decision (%q)", prev, p, parsed.decision)
		}
		seen[key] = p
		out = append(out, ex)
	}
	return out, nil
}

var errUnknownSchema = errors.New("the schema is not one the client sends")

// requestInfo is what the replay reads from a request body. Alert and round
// are read for every request and matched only for the agent's steps.
type requestInfo struct {
	step     string
	alert    string // the alert's name
	decision string
	round    int      // of a plan request, else 0
	enum     []string // the IDs the schema allows
}

// agent says whether the request is one of the agent's.
func (i requestInfo) agent() bool {
	return i.step == StepPlan || i.step == StepConclude || i.step == StepAnswer
}

// key is equal for two requests exactly when the same recording answers
// them, the offered IDs aside.
func (i requestInfo) key() string {
	if !i.agent() {
		return i.step + "\x00" + i.decision
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", i.step, i.alert, i.decision, i.round)
}

// String names the request in an error or a refusal.
func (i requestInfo) String() string {
	switch {
	case i.step == StepPlan:
		return fmt.Sprintf("step %q, alert %q, decision %q, round %d", i.step, i.alert, i.decision, i.round)
	case i.agent():
		return fmt.Sprintf("step %q, alert %q, decision %q", i.step, i.alert, i.decision)
	}
	return fmt.Sprintf("step %q, decision %q", i.step, i.decision)
}

// attrs are the log attributes that name the request.
func (i requestInfo) attrs() []any {
	a := []any{"step", i.step, "decision", i.decision}
	if i.agent() {
		a = append(a, "alert", i.alert, "round", i.round)
	}
	return a
}

// idEnum is a schema property that is an array of offered IDs.
type idEnum struct {
	Items struct {
		Enum []string `json:"enum"`
	} `json:"items"`
}

// citing is a schema property that is an array of texts, each with the
// records it cites.
type citing struct {
	Items struct {
		Properties struct {
			Evidence idEnum `json:"evidence"`
		} `json:"properties"`
	} `json:"items"`
}

// parseRequest reads the step, the alert's name, the decision line, the round
// and the enum of IDs from a chat-completion request body. The step is told
// by the schema's top-level properties: reads; hypotheses; reads and done
// (plan); hypotheses and ruledOut (conclude); answer and evidence (answer).
// It fails when the body is not JSON, has no json_schema, or the schema is
// not one of those the client sends.
func parseRequest(body []byte) (requestInfo, error) {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		ResponseFormat struct {
			JSONSchema *struct {
				Schema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return requestInfo{}, fmt.Errorf("the request is not valid JSON: %w", err)
	}
	js := req.ResponseFormat.JSONSchema
	if js == nil {
		return requestInfo{}, errors.New("the request has no json_schema")
	}
	props := js.Schema.Properties
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	var info requestInfo
	var ids idEnum
	var texts citing
	var err error
	switch strings.Join(names, ",") {
	case "reads":
		info.step, err = StepReads, json.Unmarshal(props["reads"], &ids)
	case "done,reads":
		info.step, err = StepPlan, json.Unmarshal(props["reads"], &ids)
	case "hypotheses":
		info.step, err = StepHypotheses, json.Unmarshal(props["hypotheses"], &texts)
	case "hypotheses,ruledOut":
		info.step, err = StepConclude, json.Unmarshal(props["hypotheses"], &texts)
	case "answer,evidence":
		info.step, err = StepAnswer, json.Unmarshal(props["evidence"], &ids)
	default:
		return requestInfo{}, errUnknownSchema
	}
	if err != nil {
		return requestInfo{}, errUnknownSchema
	}
	info.enum = append(ids.Items.Enum, texts.Items.Properties.Evidence.Items.Enum...)
	for _, m := range req.Messages {
		if m.Role == "user" {
			info.alert, info.decision, info.round = parseUser(m.Content, info.step == StepPlan)
			break
		}
	}
	return info, nil
}

// parseUser reads the alert's name and the decision from the first line of a
// user message that holds each and, for a plan request, the round from its
// first line. What is not found is "" or 0. No text from outside can start a
// line of the message, so these are the lines the operator wrote. The name
// ends at the first " on " of the alert line, whatever the service and the
// environment hold; a name that holds " on " itself is matched up to there,
// in the recording and in the request alike.
func parseUser(content string, plan bool) (alert, decision string, round int) {
	layout := strings.Split(layoutAlert, "%s") // "Alert: ", " on ", …
	decisionPrefix := strings.TrimSuffix(layoutDecision, "%s\n")
	lines := strings.Split(content, "\n")
	if plan {
		var last int
		if n, err := fmt.Sscanf(lines[0], strings.TrimSuffix(layoutRound, "\n"), &round, &last); n != 2 || err != nil {
			round = 0
		}
	}
	var haveAlert, haveDecision bool
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, layout[0]); ok && !haveAlert {
			haveAlert = true
			alert, _, _ = strings.Cut(rest, layout[1])
		}
		if rest, ok := strings.CutPrefix(line, decisionPrefix); ok && !haveDecision {
			haveDecision, decision = true, rest
		}
	}
	return alert, decision, round
}

// recorded is an Exchange indexed for matching.
type recorded struct {
	requestInfo          // of the recorded request
	answerIDs   []string // every ID the recorded answer names
	response    []byte
}

// parseExchange indexes an Exchange: what its request says and the IDs its
// answer names. It fails when the request or the answer cannot be read, and
// when a request of the agent lacks the alert line or a plan request its
// round.
func parseExchange(ex Exchange) (recorded, error) {
	info, err := parseRequest(ex.Request)
	if err != nil {
		return recorded{}, fmt.Errorf("recorded request: %w", err)
	}
	if info.decision == "" {
		return recorded{}, errors.New("recorded request has no decision line")
	}
	if ex.Step != info.step {
		return recorded{}, fmt.Errorf("step is %q but the request is a %q request", ex.Step, info.step)
	}
	if info.agent() && info.alert == "" {
		return recorded{}, errors.New("recorded request has no alert line")
	}
	if info.step == StepPlan && info.round < 1 {
		return recorded{}, errors.New("recorded request has no round line")
	}
	var cr completionResponse
	if err := json.Unmarshal(ex.Response, &cr); err != nil || len(cr.Choices) == 0 || cr.Choices[0].Message.Content == nil {
		return recorded{}, errors.New("recorded response has no message content")
	}
	// Every shape the client asks for, read at once: a step's answer holds
	// only its own fields.
	var a struct {
		Reads      []string     `json:"reads"`
		Hypotheses []Hypothesis `json:"hypotheses"`
		RuledOut   []Hypothesis `json:"ruledOut"`
		Evidence   []string     `json:"evidence"`
	}
	if err := json.Unmarshal([]byte(*cr.Choices[0].Message.Content), &a); err != nil {
		return recorded{}, fmt.Errorf("recorded answer: %w", err)
	}
	ids := append(a.Reads, a.Evidence...)
	for _, h := range append(a.Hypotheses, a.RuledOut...) {
		ids = append(ids, h.Evidence...)
	}
	return recorded{requestInfo: info, answerIDs: ids, response: ex.Response}, nil
}

// NewReplay serves recorded answers instead of a model: POST /chat/completions
// and GET /healthz. A request is matched by step (from its schema) and the
// decision line of its message, and a request of the agent also by the
// alert's name and, for a plan, the round. The recording that matches is
// answered, unchanged, only if every ID in the recorded answer is in the
// request's enum. Measured values are never compared: live ones differ from
// the recorded ones. Anything else gets 422 naming what was matched on, and a
// body that is not JSON or has no json_schema gets 400. Request bodies are
// never logged. NewReplay expects recordings as LoadRecordings returns them;
// an exchange that cannot be indexed is skipped with a warning naming its
// scenario and step.
func NewReplay(rec []Exchange) http.Handler {
	var index []recorded
	for _, ex := range rec {
		r, err := parseExchange(ex)
		if err != nil {
			slog.Warn("advisor replay skips a recording", "scenario", ex.Scenario, "step", ex.Step, "error", err)
			continue
		}
		index = append(index, r)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			slog.Info("advisor replay", "status", http.StatusBadRequest, "error", "unreadable body")
			http.Error(w, "cannot read the request body", http.StatusBadRequest)
			return
		}
		info, err := parseRequest(body)
		if err != nil {
			if errors.Is(err, errUnknownSchema) {
				slog.Info("advisor replay", "status", http.StatusUnprocessableEntity, "error", "unknown schema")
				http.Error(w, err.Error(), http.StatusUnprocessableEntity)
				return
			}
			slog.Info("advisor replay", "status", http.StatusBadRequest, "error", "bad request")
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		key := info.key()
		for _, c := range index {
			if c.key() != key {
				continue
			}
			if !allIn(c.answerIDs, info.enum) {
				slog.Info("advisor replay", append(info.attrs(),
					"status", http.StatusUnprocessableEntity, "error", "recorded answer names an ID the request does not offer")...)
				http.Error(w, fmt.Sprintf("the recorded answer for %s names an ID the request does not offer", info),
					http.StatusUnprocessableEntity)
				return
			}
			slog.Info("advisor replay", append(info.attrs(), "status", http.StatusOK)...)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(c.response)
			return
		}
		slog.Info("advisor replay", append(info.attrs(), "status", http.StatusUnprocessableEntity, "error", "no recording")...)
		http.Error(w, fmt.Sprintf("no recorded answer for %s", info), http.StatusUnprocessableEntity)
	})
	return mux
}

func allIn(ids, enum []string) bool {
	for _, id := range ids {
		if !slices.Contains(enum, id) {
			return false
		}
	}
	return true
}
