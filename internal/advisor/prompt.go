// Package advisor asks an optional language model, through an
// OpenAI-compatible chat-completion API, which further reads would help and
// what the evidence suggests, and checks everything it answers. The model's
// text is advice: it never changes a decision, and nothing it returns becomes
// a query, an address or a credential.
package advisor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
)

// The two system prompts. Any change to them, or to the schema templates
// below, changes PromptRevision.
const (
	systemReads = `You help an on-call engineer investigate a Kubernetes incident.
You are given the alert, the next step an automatic procedure decided on, the measurements taken so far, and a catalogue of further measurements that can be read.
A record marked "not measured" means the monitoring source could not be read; it says nothing about the system being monitored.
Choose the reads from the catalogue that would best tell apart the likely causes of the incident, most useful first. Choose none if the measurements so far already suffice.
Prefer reads from a source that has answered: a read from a source whose records are all "not measured" will fail the same way.
Reply with JSON only, matching the given schema.`

	systemHypotheses = `You help an on-call engineer understand a Kubernetes incident.
You are given the alert, the next step an automatic procedure decided on, the measurements taken, and the procedure's own hypothesis if it has one.
A record marked "not measured" means the monitoring source could not be read; it says nothing about the system being monitored.
Give one to three hypotheses about the cause, most likely first, one sentence each. If the measured evidence supports fewer than three, give fewer; one is fine.
Use only what the evidence shows. Do not build a hypothesis on a record that was not measured.
Write in words only. The text of a hypothesis must not contain any digit or number, not even one copied from the evidence: a hypothesis with a digit in it is discarded. Say "most", "few", "all" or "none" instead, and point to the evidence by listing its IDs in the evidence list, not in the text.
Reply with JSON only, matching the given schema.`
)

// Schema templates. {{max}} becomes the read limit and {{ids}} a JSON array of
// the IDs the operator offers.
const (
	readsSchema = `{"type":"object","properties":{"reads":{"type":"array","maxItems":{{max}},` +
		`"items":{"type":"string","enum":{{ids}}}}},"required":["reads"],"additionalProperties":false}`

	hypothesesSchema = `{"type":"object","properties":{"hypotheses":{"type":"array","minItems":1,"maxItems":3,` +
		`"items":{"type":"object","properties":{"text":{"type":"string","maxLength":300},` +
		`"evidence":{"type":"array","minItems":1,"items":{"type":"string","enum":{{ids}}}}},` +
		`"required":["text","evidence"],"additionalProperties":false}}},` +
		`"required":["hypotheses"],"additionalProperties":false}`
)

// The fixed wording of the user message. Every string here is part of
// PromptRevision, so a recording made with other wording is detected.
const (
	layoutAlert      = "Alert: %s on %s (%s).\n"
	layoutDecision   = "Decision: %s\n"
	layoutEvidence   = "Evidence:\n"
	layoutNoEvidence = "(nothing has been measured)\n"
	layoutRecord     = "%s %s" // ID, description
	layoutTable      = ", table: %s"
	layoutRow        = "%s = %s %s" // label, value, unit
	layoutRowSep     = "; "
	layoutMoreRows   = "; more rows not shown"
	layoutValue      = ": %s %s" // value, unit
	layoutErrorClass = ": not measured (%s)"
	layoutError      = ": not measured (error)"
	layoutMissing    = ": not measured (no data)"
	layoutCatalogue  = "Catalogue of further reads:\n"
	layoutUnread     = "%s: %s\n" // ID, description
	layoutLimit      = "Choose at most %d.\n"
	layoutHypothesis = "Playbook hypothesis: %s\n"
)

// promptParts lists every fixed text a request is built from, in a fixed
// order: the system prompts, the schema templates and the user-message
// layout.
func promptParts() []string {
	return []string{
		systemReads, systemHypotheses, readsSchema, hypothesesSchema,
		layoutAlert, layoutDecision, layoutEvidence, layoutNoEvidence, layoutRecord, layoutTable, layoutRow,
		layoutRowSep, layoutMoreRows, layoutValue, layoutErrorClass, layoutError, layoutMissing,
		layoutCatalogue, layoutUnread, layoutLimit, layoutHypothesis,
	}
}

// Step names: the schema name of each request and the Step of an Exchange.
const (
	StepReads      = "reads"
	StepHypotheses = "hypotheses"
)

// PromptRevision identifies the system prompts, schema templates and
// user-message layout the requests are built from: "sha256:" and the first 12
// hex digits of a digest over all of them.
func PromptRevision() string { return revision(promptParts()...) }

// revision digests the parts, each preceded by its length so that moving
// text from one part to the next changes the result.
func revision(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))[:12]
}

// DecisionLine is the fixed-format line that tells the model the stored
// decision: "action <id>", "query <id>" or "none".
func DecisionLine(kind, id string) string {
	switch kind {
	case "action", "query":
		return kind + " " + id
	}
	return "none"
}

// Alert is what the model is told about the alert.
type Alert struct{ Name, Service, Environment string }

// Input is everything a request is built from.
type Input struct {
	Alert    Alert
	Decision string              // a DecisionLine
	Evidence []evidence.Evidence // everything read so far, in ID order
	// Describe returns the catalogue description of a query.
	Describe func(queryID string) string
	// Unread is offered in step one; the caller caps and orders it.
	Unread     []evidence.Query
	MaxReads   int
	Hypothesis string // the playbook's, "" if none
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type jsonSchema struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

type responseFormat struct {
	Type       string     `json:"type"`
	JSONSchema jsonSchema `json:"json_schema"`
}

// request is a chat-completion request body. Temperature and Stream are
// always sent; ReasoningEffort only when configured.
type request struct {
	Model           string         `json:"model"`
	Messages        []message      `json:"messages"`
	Temperature     float64        `json:"temperature"`
	Stream          bool           `json:"stream"`
	ResponseFormat  responseFormat `json:"response_format"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
}

// readsRequest builds the step-one body. It fails when nothing is offered:
// an empty enum is not a usable schema.
func readsRequest(model, effort string, in Input) ([]byte, error) {
	ids := make([]string, len(in.Unread))
	for i, q := range in.Unread {
		ids[i] = q.ID
	}
	if len(ids) == 0 {
		return nil, errors.New("no unread entry to offer")
	}
	var w strings.Builder
	header(&w, in)
	w.WriteString(layoutCatalogue)
	for _, q := range in.Unread {
		fmt.Fprintf(&w, layoutUnread, kube.Printable(q.ID), describe(in, q.ID))
	}
	fmt.Fprintf(&w, layoutLimit, in.MaxReads)
	return build(model, effort, StepReads, systemReads, readsSchema, in.MaxReads, ids, w.String())
}

// hypothesesRequest builds the step-two body. It fails when no record is
// available: there would be nothing to cite.
func hypothesesRequest(model, effort string, in Input) ([]byte, error) {
	ids := availableIDs(in.Evidence)
	if len(ids) == 0 {
		return nil, errors.New("no available record to cite")
	}
	var w strings.Builder
	header(&w, in)
	if in.Hypothesis != "" {
		fmt.Fprintf(&w, layoutHypothesis, kube.Printable(in.Hypothesis))
	}
	return build(model, effort, StepHypotheses, systemHypotheses, hypothesesSchema, 0, ids, w.String())
}

func build(model, effort, name, system, schema string, maxItems int, ids []string, user string) ([]byte, error) {
	enum, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	filled := strings.NewReplacer("{{max}}", strconv.Itoa(maxItems), "{{ids}}", string(enum)).Replace(schema)
	return json.Marshal(request{
		Model:    model,
		Messages: []message{{Role: "system", Content: system}, {Role: "user", Content: user}},
		Stream:   false,
		ResponseFormat: responseFormat{
			Type:       "json_schema",
			JSONSchema: jsonSchema{Name: name, Strict: true, Schema: json.RawMessage(filled)},
		},
		ReasoningEffort: effort,
	})
}

// header writes the alert, decision and evidence lines both steps share.
// Everything is printable text on its own line; a record shows its ID,
// description, and value, rows, "no data" or error class, never error text.
func header(w *strings.Builder, in Input) {
	a := in.Alert
	fmt.Fprintf(w, layoutAlert, kube.Printable(a.Name), kube.Printable(a.Service), kube.Printable(a.Environment))
	fmt.Fprintf(w, layoutDecision, kube.Printable(in.Decision))
	w.WriteString(layoutEvidence)
	if len(in.Evidence) == 0 {
		w.WriteString(layoutNoEvidence)
	}
	for _, e := range in.Evidence {
		fmt.Fprintf(w, layoutRecord, kube.Printable(e.ID), describe(in, e.QueryID))
		unit := kube.Printable(e.Unit)
		switch {
		case e.State == evidence.StateAvailable && len(e.Rows) > 0:
			rows := make([]string, len(e.Rows))
			for i, r := range e.Rows {
				rows[i] = fmt.Sprintf(layoutRow, kube.Printable(r.Label), formatValue(r.Value), unit)
			}
			fmt.Fprintf(w, layoutTable, strings.Join(rows, layoutRowSep))
			if e.Truncated {
				w.WriteString(layoutMoreRows)
			}
		case e.State == evidence.StateAvailable:
			fmt.Fprintf(w, layoutValue, formatValue(e.Value), unit)
		case e.State == evidence.StateError && e.ErrorClass != "":
			fmt.Fprintf(w, layoutErrorClass, kube.Printable(e.ErrorClass))
		case e.State == evidence.StateError:
			w.WriteString(layoutError)
		default:
			w.WriteString(layoutMissing)
		}
		w.WriteString("\n")
	}
}

func describe(in Input, queryID string) string {
	d := ""
	if in.Describe != nil {
		d = in.Describe(queryID)
	}
	if d == "" {
		d = queryID
	}
	return kube.Printable(d)
}

func formatValue(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// availableIDs lists the IDs of the available records, in order.
func availableIDs(ev []evidence.Evidence) []string {
	var ids []string
	for _, e := range ev {
		if e.State == evidence.StateAvailable {
			ids = append(ids, e.ID)
		}
	}
	return ids
}
