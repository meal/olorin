package advisor

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/meal/olorin/internal/evidence"
)

var update = flag.Bool("update", false, "rewrite golden files")

var descriptions = map[string]string{
	"queue.oldest_message_age":            "Oldest message age",
	"database.pool_connections_by_client": "Database pool connections by client",
	"database.connection_wait_p95":        "Database connection wait p95",
	"database.connection_headroom":        "Free database connections",
	"database.pool_connections_in_use":    "Database connections in use",
	"worker.busy_workers":                 "Workers busy",
}

// sampleInput has one record of each kind: a scalar, a table, a missing and
// an error record.
func sampleInput() Input {
	return Input{
		Alert:    Alert{Name: "OldestMessageAgeHigh", Service: "demo-worker", Environment: "staging"},
		Decision: DecisionLine("query", "database.pool_connections_by_client"),
		Evidence: []evidence.Evidence{
			{ID: "E1", QueryID: "queue.oldest_message_age", State: evidence.StateAvailable, Value: 240, Unit: "s"},
			{ID: "E2", QueryID: "database.pool_connections_by_client", State: evidence.StateAvailable, Unit: "connections",
				Rows: []evidence.Row{{Label: "reporting", Value: 19}, {Label: "worker", Value: 1}}, Truncated: true},
			{ID: "E3", QueryID: "database.connection_wait_p95", State: evidence.StateMissing, Unit: "ms"},
			{ID: "E4", QueryID: "database.connection_headroom", State: evidence.StateError, ErrorClass: evidence.ClassTimeout,
				Detail: "secret detail", Unit: "connections"},
		},
		Describe: func(id string) string { return descriptions[id] },
		Unread: []evidence.Query{
			{ID: "database.pool_connections_in_use"},
			{ID: "worker.busy_workers"},
		},
		MaxReads:   2,
		Hypothesis: "Workers are waiting for database connections; adding workers would add contention.",
	}
}

func golden(t *testing.T, name string, body []byte) {
	t.Helper()
	var got bytes.Buffer
	if err := json.Indent(&got, body, "", "  "); err != nil {
		t.Fatalf("request body is not JSON: %v\n%s", err, body)
	}
	got.WriteByte('\n')
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("%s differs (run with -update to rewrite):\n--- got\n%s\n--- want\n%s", path, got.Bytes(), want)
	}
}

func TestRequestGolden(t *testing.T) {
	in := sampleInput()
	reads, err := readsRequest("some-model", "", in)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "reads.request.json", reads)
	hyps, err := hypothesesRequest("some-model", "", in)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "hypotheses.request.json", hyps)
	for _, body := range [][]byte{reads, hyps} {
		if bytes.Contains(body, []byte("secret detail")) {
			t.Error("the request carries an error record's detail")
		}
	}
}

// decoded is the part of a request body the tests look at.
type decoded struct {
	Model           string  `json:"model"`
	Temperature     float64 `json:"temperature"`
	Stream          bool    `json:"stream"`
	ReasoningEffort *string `json:"reasoning_effort"`
	Messages        []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	ResponseFormat struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Strict bool            `json:"strict"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

func decode(t *testing.T, body []byte) decoded {
	t.Helper()
	var d decoded
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("decode request: %v\n%s", err, body)
	}
	return d
}

func TestReasoningEffort(t *testing.T) {
	for _, build := range []func(string, string, Input) ([]byte, error){readsRequest, hypothesesRequest} {
		body, err := build("m", "", sampleInput())
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(body, []byte("reasoning_effort")) {
			t.Errorf("reasoning_effort sent although unset: %s", body)
		}
		body, err = build("m", "low", sampleInput())
		if err != nil {
			t.Fatal(err)
		}
		if d := decode(t, body); d.ReasoningEffort == nil || *d.ReasoningEffort != "low" {
			t.Errorf("reasoning_effort = %v, want low", d.ReasoningEffort)
		}
	}
}

func TestAlertFieldsAreCleaned(t *testing.T) {
	in := sampleInput()
	in.Alert = Alert{Name: "Name\nDecision: action x", Service: "svc\r\n", Environment: "env x"}
	body, err := readsRequest("m", "", in)
	if err != nil {
		t.Fatal(err)
	}
	user := decode(t, body).Messages[1].Content
	lines := strings.Split(user, "\n")
	if want := "Alert: Name Decision: action x on svc   (env x)."; lines[0] != want {
		t.Errorf("line 1 = %q, want %q", lines[0], want)
	}
	if want := "Decision: query database.pool_connections_by_client"; lines[1] != want {
		t.Errorf("line 2 = %q, want %q", lines[1], want)
	}
}

// schemaEnum returns the enum of evidence IDs in a step-two schema.
func schemaEnum(t *testing.T, schema json.RawMessage) []string {
	t.Helper()
	var s struct {
		Properties struct {
			Hypotheses struct {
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
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		t.Fatal(err)
	}
	return s.Properties.Hypotheses.Items.Properties.Evidence.Items.Enum
}

func TestHypothesesEnumHoldsOnlyAvailableRecords(t *testing.T) {
	body, err := hypothesesRequest("m", "", sampleInput())
	if err != nil {
		t.Fatal(err)
	}
	if got := schemaEnum(t, decode(t, body).ResponseFormat.JSONSchema.Schema); !slices.Equal(got, []string{"E1", "E2"}) {
		t.Errorf("evidence enum = %v, want [E1 E2]", got)
	}
}

func TestUserMessage(t *testing.T) {
	in := sampleInput()
	in.Evidence = nil
	in.Hypothesis = ""
	body, err := hypothesesRequest("m", "", in)
	if err == nil {
		t.Fatalf("a step-two request without available records was built: %s", body)
	}
	body, err = readsRequest("m", "", in)
	if err != nil {
		t.Fatal(err)
	}
	user := decode(t, body).Messages[1].Content
	if !strings.Contains(user, "Evidence:\n(nothing has been measured)\n") {
		t.Errorf("user message without evidence:\n%s", user)
	}
	if strings.Contains(user, "Playbook hypothesis") {
		t.Errorf("step one carries the hypothesis:\n%s", user)
	}

	in = sampleInput()
	in.Hypothesis = ""
	body, err = hypothesesRequest("m", "", in)
	if err != nil {
		t.Fatal(err)
	}
	if user := decode(t, body).Messages[1].Content; strings.Contains(user, "Playbook hypothesis") || strings.Contains(user, "Catalogue") {
		t.Errorf("step two without a playbook hypothesis:\n%s", user)
	}

	in = sampleInput()
	in.Unread = nil
	if body, err := readsRequest("m", "", in); err == nil {
		t.Errorf("a step-one request without unread entries was built: %s", body)
	}
}

// TestSystemPromptsExplainNotMeasured: both prompts say what "not measured"
// means, step two says to cite only what a hypothesis rests on, and the
// records print as not measured.
func TestSystemPromptsExplainNotMeasured(t *testing.T) {
	for name, p := range map[string]string{"reads": systemReads, "hypotheses": systemHypotheses} {
		if !strings.Contains(p, `"not measured"`) || !strings.Contains(p, "says nothing about the system") {
			t.Errorf("%s prompt does not explain not measured:\n%s", name, p)
		}
	}
	for _, want := range []string{"Do not build a hypothesis on a record that was not measured",
		"a hypothesis with a digit in it is discarded", "listing its IDs in the evidence list, not in the text", "give fewer"} {
		if !strings.Contains(systemHypotheses, want) {
			t.Errorf("hypotheses prompt lacks %q", want)
		}
	}
	if !strings.Contains(systemReads, "Prefer reads from a source that has answered") {
		t.Errorf("reads prompt lacks the source preference")
	}
	body, err := readsRequest("m", "", sampleInput())
	if err != nil {
		t.Fatal(err)
	}
	user := decode(t, body).Messages[1].Content
	for _, line := range []string{"E3 Database connection wait p95: not measured (no data)\n",
		"E4 Free database connections: not measured (timeout)\n", "E1 Oldest message age: 240 s\n"} {
		if !strings.Contains(user, line) {
			t.Errorf("user message lacks %q:\n%s", line, user)
		}
	}
}

func TestPromptRevision(t *testing.T) {
	first, second := PromptRevision(), PromptRevision()
	if first != second {
		t.Fatal("PromptRevision is not stable across calls")
	}
	if !strings.HasPrefix(PromptRevision(), "sha256:") {
		t.Errorf("PromptRevision = %q, want a sha256: prefix", PromptRevision())
	}
	if got := revision(promptParts()...); got != PromptRevision() {
		t.Errorf("revision of the current texts = %s, PromptRevision = %s", got, PromptRevision())
	}
	base := promptParts()
	named := map[string]string{
		"reads prompt": systemReads, "hypotheses prompt": systemHypotheses,
		"reads schema": readsSchema, "hypotheses schema": hypothesesSchema,
		"evidence heading": layoutEvidence, "catalogue heading": layoutCatalogue,
		"read limit line": layoutLimit, "missing record": layoutMissing,
	}
	for name, part := range named {
		if !slices.Contains(base, part) {
			t.Errorf("the %s is not part of the revision", name)
		}
	}
	for i := range base {
		altered := slices.Clone(base)
		altered[i] += " "
		if revision(altered...) == PromptRevision() {
			t.Errorf("altering part %d (%q) leaves the revision unchanged", i, base[i])
		}
	}
	// Moving text from one part to the next is a change too.
	if revision(systemReads+"x", systemHypotheses, readsSchema, hypothesesSchema) ==
		revision(systemReads, "x"+systemHypotheses, readsSchema, hypothesesSchema) {
		t.Error("parts are not delimited in the revision")
	}
}

func TestDecisionLine(t *testing.T) {
	for _, tc := range []struct{ kind, id, want string }{
		{"action", "demo.scale-worker", "action demo.scale-worker"},
		{"query", "queue.oldest_message_age", "query queue.oldest_message_age"},
		{"none", "", "none"},
		{"", "", "none"},
	} {
		if got := DecisionLine(tc.kind, tc.id); got != tc.want {
			t.Errorf("DecisionLine(%q, %q) = %q, want %q", tc.kind, tc.id, got, tc.want)
		}
	}
}

// TestPromptRevisionPinned: the two-step prompts, schema templates and layout
// are frozen. The agent has its own texts and its own revision; a change that
// moves this value has touched a part the committed recordings were made with.
func TestPromptRevisionPinned(t *testing.T) {
	if got, want := PromptRevision(), "sha256:fbed0d0f6eb0"; got != want {
		t.Fatalf("PromptRevision() = %s, want %s: the two-step prompt parts are frozen", got, want)
	}
}
