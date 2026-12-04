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
// complete exchange, on two exchanges answering the same step and decision, and
// on a directory without recordings.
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
		key := parsed.step + "\x00" + parsed.decision
		if prev, ok := seen[key]; ok {
			return nil, fmt.Errorf("%s and %s answer the same step and decision (%q)", prev, p, parsed.decision)
		}
		seen[key] = p
		out = append(out, ex)
	}
	return out, nil
}

var errUnknownSchema = errors.New("the schema is neither a reads nor a hypotheses schema")

// requestInfo is what the replay reads from a request body.
type requestInfo struct {
	step     string
	decision string
	enum     []string // the IDs the schema allows
}

// parseRequest reads the step (the schema's one top-level property), the
// decision line and the enum of IDs from a chat-completion request body. It
// fails when the body is not JSON, has no json_schema, or the schema is not
// one of the two the client sends.
func parseRequest(body []byte) (requestInfo, error) {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		ResponseFormat struct {
			JSONSchema *struct {
				Schema struct {
					Properties struct {
						Reads *struct {
							Items struct {
								Enum []string `json:"enum"`
							} `json:"items"`
						} `json:"reads"`
						Hypotheses *struct {
							Items struct {
								Properties struct {
									Evidence struct {
										Items struct {
											Enum []string `json:"enum"`
										} `json:"items"`
									} `json:"evidence"`
								} `json:"properties"`
							} `json:"items"`
						} `json:"hypotheses"`
					} `json:"properties"`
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
	var info requestInfo
	props := js.Schema.Properties
	switch {
	case props.Reads != nil && props.Hypotheses == nil:
		info.step, info.enum = StepReads, props.Reads.Items.Enum
	case props.Hypotheses != nil && props.Reads == nil:
		info.step, info.enum = StepHypotheses, props.Hypotheses.Items.Properties.Evidence.Items.Enum
	default:
		return requestInfo{}, errUnknownSchema
	}
	prefix := strings.TrimSuffix(layoutDecision, "%s\n")
	for _, m := range req.Messages {
		if m.Role != "user" {
			continue
		}
		for _, line := range strings.Split(m.Content, "\n") {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				info.decision = rest
				return info, nil
			}
		}
	}
	return info, nil
}

// recorded is an Exchange indexed for matching.
type recorded struct {
	step, decision string
	answerIDs      []string // every ID the recorded answer names
	response       []byte
}

// parseExchange indexes an Exchange: its request's step and decision and the
// IDs its answer names. It fails when the request or the answer cannot be read.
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
	var cr completionResponse
	if err := json.Unmarshal(ex.Response, &cr); err != nil || len(cr.Choices) == 0 || cr.Choices[0].Message.Content == nil {
		return recorded{}, errors.New("recorded response has no message content")
	}
	var ids []string
	content := *cr.Choices[0].Message.Content
	switch info.step {
	case StepReads:
		var a struct {
			Reads []string `json:"reads"`
		}
		if err := json.Unmarshal([]byte(content), &a); err != nil {
			return recorded{}, fmt.Errorf("recorded answer: %w", err)
		}
		ids = a.Reads
	case StepHypotheses:
		var a struct {
			Hypotheses []Hypothesis `json:"hypotheses"`
		}
		if err := json.Unmarshal([]byte(content), &a); err != nil {
			return recorded{}, fmt.Errorf("recorded answer: %w", err)
		}
		for _, h := range a.Hypotheses {
			ids = append(ids, h.Evidence...)
		}
	}
	return recorded{step: info.step, decision: info.decision, answerIDs: ids, response: ex.Response}, nil
}

// NewReplay serves recorded answers instead of a model: POST /chat/completions
// and GET /healthz. A request is matched by step (from its schema) and the
// decision line of its message; the recording with the same step and decision
// is answered, unchanged, only if every ID in the recorded answer is in the
// request's enum. Anything else gets 422 naming the step and decision, and a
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
		for _, c := range index {
			if c.step != info.step || c.decision != info.decision {
				continue
			}
			if !allIn(c.answerIDs, info.enum) {
				slog.Info("advisor replay", "step", info.step, "decision", info.decision,
					"status", http.StatusUnprocessableEntity, "error", "recorded answer names an ID the request does not offer")
				http.Error(w, fmt.Sprintf("the recorded answer for step %q, decision %q names an ID the request does not offer",
					info.step, info.decision), http.StatusUnprocessableEntity)
				return
			}
			slog.Info("advisor replay", "step", info.step, "decision", info.decision, "status", http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(c.response)
			return
		}
		slog.Info("advisor replay", "step", info.step, "decision", info.decision,
			"status", http.StatusUnprocessableEntity, "error", "no recording")
		http.Error(w, fmt.Sprintf("no recorded answer for step %q, decision %q", info.step, info.decision),
			http.StatusUnprocessableEntity)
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
