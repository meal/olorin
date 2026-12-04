package advisor

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/meal/olorin/internal/evidence"
)

func replayServer(t *testing.T) (*httptest.Server, []Exchange) {
	t.Helper()
	rec := loadRecordingsT(t)
	srv := httptest.NewServer(NewReplay(rec))
	t.Cleanup(srv.Close)
	return srv, rec
}

func scenarioInput(t *testing.T, name string, reads []string) (*scenario, Input) {
	t.Helper()
	s, err := loadScenario(filepath.Join(scenarioDir, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	in := s.input()
	s.addReads(&in, reads)
	return s, in
}

// What the real model chose in each scenario, and the evidence its
// hypotheses cite.
var replayCases = []struct {
	scenario string
	reads    []string
	cites    []string // every evidence ID of the recorded hypotheses, in order
}{
	{"a-scale", nil, []string{"E1", "E2", "E3", "E4", "E6", "E3", "E4", "E5", "E6"}},
	{"b-pool", nil, []string{"E3", "E4", "E7", "E8", "E9", "E3", "E4", "E5", "E6"}},
	{"c-prometheus-down", []string{"worker.busy_workers", "database.pool_connections_in_use"}, []string{"E5"}},
	{"no-procedure", []string{"worker.ready_replicas", "queue.enqueue_rate", "queue.dequeue_rate", "database.connection_wait_p95"},
		[]string{"E2", "E3", "E1", "E3", "E4", "E1"}},
}

func TestReplayAnswersEveryScenario(t *testing.T) {
	srv, _ := replayServer(t)
	c := &Client{URL: srv.URL, Model: "any"}
	for _, tc := range replayCases {
		t.Run(tc.scenario, func(t *testing.T) {
			_, in := scenarioInput(t, tc.scenario, nil)
			reads, aerr := c.ChooseReads(context.Background(), in)
			if aerr != nil {
				t.Fatalf("ChooseReads: %v", aerr)
			}
			if !slices.Equal(reads, tc.reads) {
				t.Errorf("reads %v, want %v", reads, tc.reads)
			}
			_, in = scenarioInput(t, tc.scenario, reads)
			kept, dropped, aerr := c.Explain(context.Background(), in)
			if aerr != nil {
				t.Fatalf("Explain: %v", aerr)
			}
			var cites []string
			for _, h := range kept {
				cites = append(cites, h.Evidence...)
			}
			if len(kept) == 0 || dropped != 0 || !slices.Equal(cites, tc.cites) {
				t.Errorf("kept %d, dropped %d, cited %v; want every recorded hypothesis, citing %v", len(kept), dropped, cites, tc.cites)
			}
		})
	}
}

func TestReplayServesTheRecordedBodyUnchanged(t *testing.T) {
	srv, rec := replayServer(t)
	for _, ex := range rec {
		resp, err := http.Post(srv.URL+"/chat/completions", "application/json", bytes.NewReader(ex.Request))
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || !bytes.Equal(buf.Bytes(), ex.Response) {
			t.Errorf("%s.%s: status %d, body equals the recording: %v", ex.Scenario, ex.Step, resp.StatusCode, bytes.Equal(buf.Bytes(), ex.Response))
		}
	}
}

func post(t *testing.T, srv *httptest.Server, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func TestReplayRefusesWhatTheRecordingDoesNotFit(t *testing.T) {
	srv, _ := replayServer(t)
	c := &Client{URL: srv.URL, Model: "any"}

	t.Run("reads: the enum lacks a recorded ID", func(t *testing.T) {
		_, in := scenarioInput(t, "c-prometheus-down", nil)
		in.Unread = slices.DeleteFunc(in.Unread, func(q evidence.Query) bool { return q.ID == "worker.busy_workers" })
		_, aerr := c.ChooseReads(context.Background(), in)
		if aerr == nil || aerr.Class != evidence.ClassBadResponse {
			t.Errorf("error %v, want bad_response", aerr)
		}
		body, _ := readsRequest("m", "", in)
		if code, msg := post(t, srv, string(body)); code != 422 || !strings.Contains(msg, `"reads"`) || !strings.Contains(msg, "query queue.oldest_message_age") {
			t.Errorf("status %d, body %q; want 422 naming the step and the decision", code, msg)
		}
	})
	t.Run("hypotheses: the enum lacks a cited ID", func(t *testing.T) {
		_, in := scenarioInput(t, "c-prometheus-down", []string{"worker.busy_workers", "database.pool_connections_in_use"})
		// E5 is the only available record the model saw; offer E1 instead, so
		// that a request is still made.
		for i := range in.Evidence {
			switch in.Evidence[i].ID {
			case "E1":
				in.Evidence[i] = evidence.Evidence{ID: "E1", QueryID: in.Evidence[i].QueryID, State: evidence.StateAvailable, Value: 1, Unit: "seconds"}
			case "E5":
				in.Evidence[i].State = evidence.StateMissing
			}
		}
		_, _, aerr := c.Explain(context.Background(), in)
		if aerr == nil || aerr.Class != evidence.ClassBadResponse {
			t.Errorf("error %v, want bad_response", aerr)
		}
		body, _ := hypothesesRequest("m", "", in)
		if code, msg := post(t, srv, string(body)); code != 422 || !strings.Contains(msg, `"hypotheses"`) || !strings.Contains(msg, "query queue.oldest_message_age") {
			t.Errorf("status %d, body %q; want 422 naming the step and the decision", code, msg)
		}
	})
	t.Run("unknown decision", func(t *testing.T) {
		_, in := scenarioInput(t, "a-scale", nil)
		in.Decision = "query no.such.query"
		in2 := in
		_, aerr := c.ChooseReads(context.Background(), in)
		if aerr == nil || aerr.Class != evidence.ClassBadResponse {
			t.Errorf("reads: error %v, want bad_response", aerr)
		}
		_, _, aerr = c.Explain(context.Background(), in2)
		if aerr == nil || aerr.Class != evidence.ClassBadResponse {
			t.Errorf("hypotheses: error %v, want bad_response", aerr)
		}
		body, _ := hypothesesRequest("m", "", in)
		if code, msg := post(t, srv, string(body)); code != 422 || !strings.Contains(msg, `"hypotheses"`) || !strings.Contains(msg, "query no.such.query") {
			t.Errorf("status %d, body %q; want 422 naming the step and the decision", code, msg)
		}
	})
}

func TestReplayBadRequests(t *testing.T) {
	srv, _ := replayServer(t)
	for name, tt := range map[string]struct {
		body string
		want int
	}{
		"not JSON":                {"not json", 400},
		"no json_schema":          {`{"model":"m","messages":[]}`, 400},
		"unknown schema":          {`{"response_format":{"type":"json_schema","json_schema":{"name":"x","schema":{"properties":{"other":{}}}}}}`, 422},
		"schema with both steps":  {`{"response_format":{"json_schema":{"schema":{"properties":{"reads":{},"hypotheses":{}}}}}}`, 422},
		"schema without decision": {`{"messages":[{"role":"user","content":"hello"}],"response_format":{"json_schema":{"schema":{"properties":{"reads":{"items":{"enum":["a"]}}}}}}}`, 422},
	} {
		if code, msg := post(t, srv, tt.body); code != tt.want {
			t.Errorf("%s: status %d (%s), want %d", name, code, strings.TrimSpace(msg), tt.want)
		}
	}
	resp, err := http.Get(srv.URL + "/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /chat/completions: status %d, want 405", resp.StatusCode)
	}
}

func TestReplayHealthz(t *testing.T) {
	srv, _ := replayServer(t)
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("GET /healthz: status %d, want 200", resp.StatusCode)
	}
}

func TestReplayDoesNotLogRequestBodies(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	srv, rec := replayServer(t)
	for _, ex := range rec {
		if code, _ := post(t, srv, string(ex.Request)); code != 200 {
			t.Fatalf("%s.%s: status %d", ex.Scenario, ex.Step, code)
		}
	}
	_, in := scenarioInput(t, "a-scale", nil)
	in.Decision = "query no.such.query"
	body, _ := readsRequest("m", "", in)
	post(t, srv, string(body))

	out := logs.String()
	if strings.Count(out, "advisor replay") != len(rec)+1 {
		t.Errorf("want one log line per request, got:\n%s", out)
	}
	for _, secret := range []string{"Oldest message age", "Evidence", "Alert:", "demo-worker"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log holds request text %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "step=reads") || !strings.Contains(out, "status=422") {
		t.Errorf("the log lacks step and status:\n%s", out)
	}
}

func TestLoadRecordingsErrors(t *testing.T) {
	good, err := os.ReadFile(filepath.Join(recordingDir, "a-scale.reads.json"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(dir, name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("empty directory", func(t *testing.T) {
		if _, err := LoadRecordings(t.TempDir()); err == nil {
			t.Error("no error")
		}
	})
	t.Run("not an exchange", func(t *testing.T) {
		dir := t.TempDir()
		write(dir, "x.json", []byte(`{"scenario":"x"}`))
		if _, err := LoadRecordings(dir); err == nil {
			t.Error("no error")
		}
	})
	t.Run("two answers for one step and decision", func(t *testing.T) {
		dir := t.TempDir()
		write(dir, "a.json", good)
		write(dir, "b.json", good)
		if _, err := LoadRecordings(dir); err == nil || !strings.Contains(err.Error(), "same step and decision") {
			t.Errorf("error %v", err)
		}
	})
	t.Run("one good file", func(t *testing.T) {
		dir := t.TempDir()
		write(dir, "a.json", good)
		if rec, err := LoadRecordings(dir); err != nil || len(rec) != 1 {
			t.Errorf("%d recordings, error %v", len(rec), err)
		}
	})
}

func TestReplaySkipsAnUnusableRecordingWithAWarning(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	good := loadRecordingsT(t)
	bad := Exchange{Scenario: "broken", Step: StepReads, Request: []byte(`{}`), Response: []byte(`{}`)}
	srv := httptest.NewServer(NewReplay(append([]Exchange{bad}, good...)))
	defer srv.Close()
	if !strings.Contains(logs.String(), "scenario=broken") || !strings.Contains(logs.String(), "step=reads") {
		t.Errorf("no warning naming the skipped recording:\n%s", logs.String())
	}
	if code, _ := post(t, srv, string(good[0].Request)); code != 200 {
		t.Errorf("a usable recording is not served: status %d", code)
	}
}
