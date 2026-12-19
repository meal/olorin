package advisor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/meal/olorin/internal/evidence"
)

const scenarioDir = "../../testdata/advisor/scenarios"

// fakeModel answers like a compliant server, with constructed content that
// fits each request's schema: step one picks the last offered ID, step two
// one hypothesis citing the last offered record. It is not a model; the
// content exists only to drive Capture.
func fakeModel(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		var req decoded
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var content string
		switch req.ResponseFormat.JSONSchema.Name {
		case StepReads:
			var s struct {
				Properties struct {
					Reads struct {
						Items struct {
							Enum []string `json:"enum"`
						} `json:"items"`
					} `json:"reads"`
				} `json:"properties"`
			}
			_ = json.Unmarshal(req.ResponseFormat.JSONSchema.Schema, &s)
			ids := s.Properties.Reads.Items.Enum
			content = `{"reads":["` + ids[len(ids)-1] + `"]}`
		case StepHypotheses:
			ids := schemaEnum(t, req.ResponseFormat.JSONSchema.Schema)
			content = `{"hypotheses":[{"text":"Workers wait.","evidence":["` + ids[len(ids)-1] + `"]}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completion(content, "stop"))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func readExchange(t *testing.T, path string) Exchange {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ex Exchange
	if err := json.Unmarshal(b, &ex); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return ex
}

// twoStepScenarios returns a directory holding the committed scenarios that
// have no agent block: what the tests of the two steps capture. The committed
// scenario with an agent block is captured through the agent instead and has
// its own tests (TestRecordings, agent_capture_test.go).
func twoStepScenarios(t *testing.T) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(scenarioDir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("scenarios: %v, %v", paths, err)
	}
	dir := t.TempDir()
	kept := 0
	for _, p := range paths {
		s, err := loadScenario(p)
		if err != nil {
			t.Fatal(err)
		}
		if s.Agent != nil {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(p)), data, 0o600); err != nil {
			t.Fatal(err)
		}
		kept++
	}
	if kept != 4 {
		t.Fatalf("%d committed scenarios without an agent block, want 4", kept)
	}
	return dir
}

func TestCapture(t *testing.T) {
	srv, _ := fakeModel(t)
	out := t.TempDir()
	var report bytes.Buffer
	if err := Capture(context.Background(), &Client{URL: srv.URL, Model: "some-model"}, twoStepScenarios(t), out, &report); err != nil {
		t.Fatalf("Capture: %v", err)
	}
	wantReport := `a-scale reads: chose worker.busy_workers
a-scale hypotheses: kept 1, dropped 0
b-pool reads: chose worker.busy_workers
b-pool hypotheses: kept 1, dropped 0
c-prometheus-down reads: chose worker.busy_workers
c-prometheus-down hypotheses: kept 1, dropped 0
no-procedure reads: chose worker.busy_workers
no-procedure hypotheses: kept 1, dropped 0
`
	if report.String() != wantReport {
		t.Errorf("report:\n%s\nwant:\n%s", report.String(), wantReport)
	}
	if strings.Contains(report.String(), srv.URL) {
		t.Error("the report names the server")
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	// c-prometheus-down: the chosen read fails, so only E5 is available and
	// step two still runs.
	want := []string{
		"a-scale.hypotheses.json", "a-scale.reads.json",
		"b-pool.hypotheses.json", "b-pool.reads.json",
		"c-prometheus-down.hypotheses.json", "c-prometheus-down.reads.json",
		"no-procedure.hypotheses.json", "no-procedure.reads.json",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("files = %v, want %v", names, want)
	}
	for _, n := range names {
		ex := readExchange(t, filepath.Join(out, n))
		scenario, step, _ := strings.Cut(strings.TrimSuffix(n, ".json"), ".")
		if ex.Scenario != scenario || ex.Step != step || ex.PromptRevision != PromptRevision() {
			t.Errorf("%s: scenario %q step %q revision %q", n, ex.Scenario, ex.Step, ex.PromptRevision)
		}
		if strings.Contains(string(ex.Request), srv.URL) || strings.Contains(string(ex.Response), srv.URL) {
			t.Errorf("%s names the server", n)
		}
	}

	// b-pool: the model chose worker.busy_workers (the last offered); it
	// becomes E10 from the scenario's result, and step two can cite it.
	ex := readExchange(t, filepath.Join(out, "b-pool.hypotheses.json"))
	req := decode(t, ex.Request)
	user := req.Messages[1].Content
	if !strings.Contains(user, "Decision: query database.pool_connections_by_client\n") ||
		!strings.Contains(user, "E9 Database pool connections by client, table: reporting = 19 connections; worker = 1 connections\n") ||
		!strings.Contains(user, "E10 Workers busy: 2 workers\n") ||
		!strings.Contains(user, "Playbook hypothesis: Workers are waiting for database connections") {
		t.Errorf("b-pool step two user message:\n%s", user)
	}
	if got := schemaEnum(t, req.ResponseFormat.JSONSchema.Schema); len(got) != 10 || got[9] != "E10" {
		t.Errorf("b-pool step two enum = %v, want E1–E10", got)
	}
	var resp completionResponse
	if err := json.Unmarshal(ex.Response, &resp); err != nil || len(resp.Choices) != 1 {
		t.Errorf("b-pool response not stored as received: %s", ex.Response)
	}

	// c-prometheus-down: the chosen read is a failed record, so E5 alone is
	// offered for citing.
	ex = readExchange(t, filepath.Join(out, "c-prometheus-down.hypotheses.json"))
	req = decode(t, ex.Request)
	if !strings.Contains(req.Messages[1].Content, "E9 Workers busy: not measured (not_attempted)\n") {
		t.Errorf("c step two user message:\n%s", req.Messages[1].Content)
	}
	if got := schemaEnum(t, req.ResponseFormat.JSONSchema.Schema); !slices.Equal(got, []string{"E5"}) {
		t.Errorf("c step two enum = %v, want [E5]", got)
	}

	// no-procedure: nothing measured before; the one read becomes E1.
	ex = readExchange(t, filepath.Join(out, "no-procedure.reads.json"))
	req = decode(t, ex.Request)
	if req.Model != "some-model" || !strings.Contains(req.Messages[1].Content, "Decision: none\nEvidence:\n(nothing has been measured)\n") {
		t.Errorf("no-procedure step one:\n%s", req.Messages[1].Content)
	}
	ex = readExchange(t, filepath.Join(out, "no-procedure.hypotheses.json"))
	if got := schemaEnum(t, decode(t, ex.Request).ResponseFormat.JSONSchema.Schema); !slices.Equal(got, []string{"E1"}) {
		t.Errorf("no-procedure step two enum = %v, want [E1]", got)
	}
}

func TestCaptureStopsAtFirstError(t *testing.T) {
	srv, rec := serve(t, 500, "boom")
	out := t.TempDir()
	err := Capture(context.Background(), &Client{URL: srv.URL, Model: "m"}, scenarioDir, out, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "a-scale") || !strings.Contains(err.Error(), evidence.ClassBadResponse) {
		t.Fatalf("Capture = %v, want an error naming a-scale and bad_response", err)
	}
	if n := rec.calls.Load(); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("files written after a failed call: %v", entries)
	}
}

func TestCaptureRefusesBadScenarios(t *testing.T) {
	srv, calls := fakeModel(t)
	good, err := os.ReadFile(filepath.Join(scenarioDir, "b-pool.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"unknown field", `"maxReads": 2`, `"maxReads": 2, "extra": 1`},
		{"result for a query not offered", `"database.pool_connections_in_use": {`, `"queue.enqueue_rate": {`},
		{"unknown state", `"state": "available"`, `"state": "fine"`},
		{"unknown error class", `"value": 20,`, `"errorClass": "oops", "value": 20,`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(string(good), tc.from, tc.to, 1)
			if bad == string(good) {
				t.Fatalf("replacement %q not found", tc.from)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "x.json"), []byte(bad), 0o600); err != nil {
				t.Fatal(err)
			}
			before := calls.Load()
			if err := Capture(context.Background(), &Client{URL: srv.URL, Model: "m"}, dir, t.TempDir(), io.Discard); err == nil {
				t.Error("Capture accepted the scenario")
			}
			if calls.Load() != before {
				t.Error("a call was made for a bad scenario")
			}
		})
	}
}

// TestCaptureReportsRejectedAndSkippedSteps: a server whose answers are all
// constructed to fail the checks (a number in every hypothesis) and that
// chooses no reads. Every hypotheses step shows as fully rejected, and
// no-procedure, with nothing measured and nothing read, as skipped.
func TestCaptureReportsRejectedAndSkippedSteps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req decoded
		_ = json.Unmarshal(body, &req)
		content := `{"reads":[]}`
		if req.ResponseFormat.JSONSchema.Name == StepHypotheses {
			ids := schemaEnum(t, req.ResponseFormat.JSONSchema.Schema)
			content = `{"hypotheses":[{"text":"About 100 wait.","evidence":["` + ids[0] + `"]},{"text":"The 2nd one.","evidence":["` + ids[0] + `"]}]}`
		}
		_, _ = io.WriteString(w, completion(content, "stop"))
	}))
	t.Cleanup(srv.Close)
	var report bytes.Buffer
	if err := Capture(context.Background(), &Client{URL: srv.URL, Model: "m"}, twoStepScenarios(t), t.TempDir(), &report); err != nil {
		t.Fatal(err)
	}
	want := `a-scale reads: chose none
a-scale hypotheses: kept 0, dropped 2 (every hypothesis failed the checks)
b-pool reads: chose none
b-pool hypotheses: kept 0, dropped 2 (every hypothesis failed the checks)
c-prometheus-down reads: chose none
c-prometheus-down hypotheses: kept 0, dropped 2 (every hypothesis failed the checks)
no-procedure reads: chose none
no-procedure hypotheses: skipped, no record is available
`
	if report.String() != want {
		t.Errorf("report:\n%s\nwant:\n%s", report.String(), want)
	}
}

// TestScenariosAgree: the synthetic scenarios describe one situation each, so
// a model has no contradiction between records to comment on. Where the
// values involved are available (in the evidence or among the results):
// free plus in-use connections make the demo pool of 20, the by-client rows
// sum to the connections in use, busy workers are the busy share of ready
// workers (a demo worker is busy while it holds a message, waiting for a
// connection included), each worker holds at most one connection (the demo
// worker takes one per message; checked when the alert is about the worker,
// whose ready replicas the catalogue then reads), and producers outpace the
// workers, as in every demo scenario.
func TestScenariosAgree(t *testing.T) {
	const poolSize = 20
	paths, err := filepath.Glob(filepath.Join(scenarioDir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	for _, p := range paths {
		s, err := loadScenario(p)
		if err != nil {
			t.Fatal(err)
		}
		val := map[string]float64{}
		rows := map[string]float64{}
		workerConns := -1.0
		add := func(id string, r scenarioRecord) {
			if r.State != evidence.StateAvailable {
				return
			}
			if len(r.Rows) > 0 {
				for _, row := range r.Rows {
					rows[id] += row.Value
					if row.Label == "worker" {
						workerConns = row.Value
					}
				}
				val[id] = rows[id]
				return
			}
			val[id] = r.Value
		}
		for _, r := range s.Evidence {
			add(r.QueryID, r)
		}
		for id, r := range s.Results {
			add(id, r)
		}
		has := func(ids ...string) bool {
			for _, id := range ids {
				if _, ok := val[id]; !ok {
					return false
				}
			}
			return true
		}
		name := filepath.Base(p)
		if has("database.connection_headroom", "database.pool_connections_in_use") &&
			val["database.connection_headroom"]+val["database.pool_connections_in_use"] != poolSize {
			t.Errorf("%s: free %v + in use %v != %d", name, val["database.connection_headroom"], val["database.pool_connections_in_use"], poolSize)
		}
		if has("database.pool_connections_by_client", "database.pool_connections_in_use") &&
			val["database.pool_connections_by_client"] != val["database.pool_connections_in_use"] {
			t.Errorf("%s: by-client rows sum to %v, in use is %v", name, val["database.pool_connections_by_client"], val["database.pool_connections_in_use"])
		}
		if has("database.pool_connections_by_client", "database.connection_headroom") &&
			val["database.pool_connections_by_client"]+val["database.connection_headroom"] != poolSize {
			t.Errorf("%s: by-client rows %v + free %v != %d", name, val["database.pool_connections_by_client"], val["database.connection_headroom"], poolSize)
		}
		if has("worker.busy_ratio", "worker.ready_replicas", "worker.busy_workers") &&
			val["worker.busy_ratio"]*val["worker.ready_replicas"] != val["worker.busy_workers"] {
			t.Errorf("%s: busy share %v of %v ready is not %v busy workers", name, val["worker.busy_ratio"], val["worker.ready_replicas"], val["worker.busy_workers"])
		}
		// The ready replicas are the target's: only when the alert is about
		// the worker are they the workers that hold connections.
		if s.Alert.Service == "demo-worker" && has("worker.ready_replicas") && workerConns > val["worker.ready_replicas"] {
			t.Errorf("%s: workers hold %v connections, but only %v are ready", name, workerConns, val["worker.ready_replicas"])
		}
		if has("queue.enqueue_rate", "queue.dequeue_rate") && val["queue.enqueue_rate"] <= val["queue.dequeue_rate"] {
			t.Errorf("%s: enqueue rate %v does not exceed dequeue rate %v", name, val["queue.enqueue_rate"], val["queue.dequeue_rate"])
		}
	}
}
