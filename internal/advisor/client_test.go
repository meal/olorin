package advisor

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meal/olorin/internal/evidence"
)

// Server answers in this file are constructed. A compliant server, bound by
// the request's schema, cannot produce several of them (a read that was not
// offered, an extra or null field, trailing data, oversized content); they
// exist to show the client refuses them whatever the server enforced.

// completion is a chat-completion body whose message content is content.
func completion(content, finish string) string {
	b, err := json.Marshal(map[string]any{
		"id":      "c1",
		"object":  "chat.completion",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": finish}},
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// serve starts a server answering every request with status and body, and
// records the last request body and headers.
type recorder struct {
	body   atomic.Value // []byte
	header atomic.Value // http.Header
	path   atomic.Value // string
	calls  atomic.Int32
}

func serve(t *testing.T, status int, body string) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.body.Store(b)
		rec.header.Store(r.Header.Clone())
		rec.path.Store(r.Method + " " + r.URL.Path)
		rec.calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestChooseReads(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"reads":["worker.busy_workers"]}`, "stop"))
	c := &Client{URL: srv.URL + "/v1/", Model: "some-model"}
	reads, err := c.ChooseReads(context.Background(), sampleInput())
	if err != nil {
		t.Fatalf("ChooseReads: %v", err)
	}
	if !slices.Equal(reads, []string{"worker.busy_workers"}) {
		t.Errorf("reads = %v", reads)
	}
	if got := rec.path.Load(); got != "POST /v1/chat/completions" {
		t.Errorf("request = %v, want POST /v1/chat/completions", got)
	}
	want, berr := readsRequest("some-model", "", sampleInput())
	if berr != nil {
		t.Fatal(berr)
	}
	if got := rec.body.Load().([]byte); string(got) != string(want) {
		t.Errorf("request body differs from the built one:\n%s\n%s", got, want)
	}
	h := rec.header.Load().(http.Header)
	if h.Get("Authorization") != "" {
		t.Errorf("Authorization sent without a token file: %q", h.Get("Authorization"))
	}
	if h.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", h.Get("Content-Type"))
	}
}

func TestChooseReadsSendsReasoning(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"reads":[]}`, "stop"))
	c := &Client{URL: srv.URL, Model: "m", Reasoning: Reasoning{Reads: "low", Hypotheses: "medium"}}
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err != nil {
		t.Fatal(err)
	}
	if d := decode(t, rec.body.Load().([]byte)); d.ReasoningEffort == nil || *d.ReasoningEffort != "low" {
		t.Errorf("step one reasoning_effort = %v, want low", d.ReasoningEffort)
	}
	srv2, rec2 := serve(t, 200, completion(`{"hypotheses":[{"text":"Workers wait.","evidence":["E1"]}]}`, "stop"))
	c.URL = srv2.URL
	if _, _, err := c.Explain(context.Background(), sampleInput()); err != nil {
		t.Fatal(err)
	}
	if d := decode(t, rec2.body.Load().([]byte)); d.ReasoningEffort == nil || *d.ReasoningEffort != "medium" {
		t.Errorf("step two reasoning_effort = %v, want medium", d.ReasoningEffort)
	}
}

func TestChooseReadsWithNothingUnreadMakesNoCall(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"reads":[]}`, "stop"))
	in := sampleInput()
	in.Unread = nil
	reads, err := (&Client{URL: srv.URL, Model: "m"}).ChooseReads(context.Background(), in)
	if err != nil || len(reads) != 0 || rec.calls.Load() != 0 {
		t.Errorf("reads %v, err %v, calls %d; want nothing", reads, err, rec.calls.Load())
	}
}

func TestExplain(t *testing.T) {
	// The second hypothesis holds a number: constructed, the prompt forbids it.
	content := `{"hypotheses":[{"text":"The reporting client holds most connections.","evidence":["E2","E1"]},` +
		`{"text":"About 100 messages wait.","evidence":["E1"]}]}`
	srv, rec := serve(t, 200, completion(content, "stop"))
	c := &Client{URL: srv.URL, Model: "m"}
	kept, dropped, err := c.Explain(context.Background(), sampleInput())
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if len(kept) != 1 || kept[0].Text != "The reporting client holds most connections." ||
		!slices.Equal(kept[0].Evidence, []string{"E2", "E1"}) || dropped != 1 {
		t.Errorf("kept %+v, dropped %d", kept, dropped)
	}
	want, berr := hypothesesRequest("m", "", sampleInput())
	if berr != nil {
		t.Fatal(berr)
	}
	if got := rec.body.Load().([]byte); string(got) != string(want) {
		t.Errorf("request body differs from the built one")
	}
}

func TestExplainWithoutAvailableRecordsMakesNoCall(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"hypotheses":[]}`, "stop"))
	in := sampleInput()
	in.Evidence = in.Evidence[2:] // missing and error only
	kept, dropped, err := (&Client{URL: srv.URL, Model: "m"}).Explain(context.Background(), in)
	if err != nil || len(kept) != 0 || dropped != 0 || rec.calls.Load() != 0 {
		t.Errorf("kept %v, dropped %d, err %v, calls %d; want nothing", kept, dropped, err, rec.calls.Load())
	}
}

func TestClientErrorClasses(t *testing.T) {
	// Both oversized answers are valid JSON padded with spaces, so only the
	// size check can refuse them.
	big := `{"reads":[]}` + strings.Repeat(" ", maxContent)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		class  string
		detail string // a fragment Detail must hold
	}{
		{"401", 401, `{"error":"no"}`, evidence.ClassForbidden, ""},
		{"403", 403, `{"error":"no"}`, evidence.ClassForbidden, ""},
		{"400 with an error body", 400, `{"error":{"message":"think value \"low\" is not supported for this model"}}`,
			evidence.ClassBadResponse, "is not supported for this model"},
		{"500", 500, "boom", evidence.ClassBadResponse, "500"},
		{"body that is not JSON", 200, "<html>", evidence.ClassBadResponse, ""},
		{"no choices", 200, `{"choices":[]}`, evidence.ClassBadResponse, ""},
		{"content null", 200, `{"choices":[{"message":{"content":null},"finish_reason":"stop"}]}`, evidence.ClassBadResponse, ""},
		{"finish_reason length", 200, completion(`{"reads":[]}`, "length"), evidence.ClassBadResponse, "length"},
		{"content is not JSON", 200, completion(`reads: none`, "stop"), evidence.ClassBadResponse, ""},
		{"content of another shape", 200, completion(`{"reads":"worker.busy_workers"}`, "stop"), evidence.ClassBadResponse, ""},
		{"content without the field", 200, completion(`{}`, "stop"), evidence.ClassBadResponse, ""},
		{"content with the field null", 200, completion(`{"reads":null}`, "stop"), evidence.ClassBadResponse, ""},
		{"content with another field", 200, completion(`{"reads":[],"why":"x"}`, "stop"), evidence.ClassBadResponse, ""},
		{"content with trailing data", 200, completion(`{"reads":[]} {}`, "stop"), evidence.ClassBadResponse, ""},
		{"read not offered", 200, completion(`{"reads":["queue.oldest_message_age"]}`, "stop"), evidence.ClassBadResponse, ""},
		{"content over 64 KiB", 200, completion(big, "stop"), evidence.ClassBadResponse, "larger than"},
		{"body over 1 MiB", 200, completion(`{"reads":[]}`, "stop") + strings.Repeat(" ", maxBody), evidence.ClassBadResponse, "larger than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, tc.status, tc.body)
			reads, err := (&Client{URL: srv.URL, Model: "m"}).ChooseReads(context.Background(), sampleInput())
			if err == nil {
				t.Fatalf("ChooseReads = %v, want error %s", reads, tc.class)
			}
			if err.Class != tc.class {
				t.Errorf("class = %q, want %q (detail %q)", err.Class, tc.class, err.Detail)
			}
			if !strings.Contains(err.Detail, tc.detail) {
				t.Errorf("detail %q lacks %q", err.Detail, tc.detail)
			}
			// Only a server that answered with an HTTP error has a status:
			// that tells it from an answer that failed the checks.
			if want := map[bool]int{true: tc.status}[tc.status != 200]; err.Status != want {
				t.Errorf("status = %d, want %d", err.Status, want)
			}
			if strings.Contains(err.Detail, srv.URL) || strings.Contains(err.Detail, strings.TrimPrefix(srv.URL, "http://")) {
				t.Errorf("detail %q names the server", err.Detail)
			}
		})
	}
}

func TestExplainErrorClasses(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"without the field", `{}`},
		{"hypotheses of another shape", `{"hypotheses":[{"text":1,"evidence":["E1"]}]}`},
		{"hypothesis with another field", `{"hypotheses":[{"text":"x","evidence":["E1"],"why":"y"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, 200, completion(tc.content, "stop"))
			_, _, err := (&Client{URL: srv.URL, Model: "m"}).Explain(context.Background(), sampleInput())
			if err == nil || err.Class != evidence.ClassBadResponse {
				t.Errorf("err = %v, want bad_response", err)
			}
		})
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	other, rec := serve(t, 200, completion(`{"reads":[]}`, "stop"))
	redirect := httptest.NewServer(http.RedirectHandler(other.URL+"/chat/completions", http.StatusFound))
	t.Cleanup(redirect.Close)
	_, err := (&Client{URL: redirect.URL, Model: "m"}).ChooseReads(context.Background(), sampleInput())
	if err == nil || err.Class != evidence.ClassBadResponse {
		t.Errorf("err = %v, want bad_response", err)
	}
	if n := rec.calls.Load(); n != 0 {
		t.Errorf("the redirect target saw %d requests, want none", n)
	}
	// A caller's client is used, but its redirect policy is not.
	_, err = (&Client{URL: redirect.URL, Model: "m", HTTP: &http.Client{}}).ChooseReads(context.Background(), sampleInput())
	if err == nil || err.Class != evidence.ClassBadResponse || rec.calls.Load() != 0 {
		t.Errorf("with a caller's client: err = %v, target calls %d", err, rec.calls.Load())
	}
}

func TestClientUnreachable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	_, aerr := (&Client{URL: "http://" + addr, Model: "m"}).ChooseReads(context.Background(), sampleInput())
	if aerr == nil || aerr.Class != evidence.ClassUnreachable {
		t.Fatalf("err = %v, want unreachable", aerr)
	}
	if strings.Contains(aerr.Detail, addr) {
		t.Errorf("detail %q names the server", aerr.Detail)
	}
}

func TestClientTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reading the body lets the server notice the client hanging up.
		_, _ = io.Copy(io.Discard, r.Body)
		select { // never answers
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs before srv.Close
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := (&Client{URL: srv.URL, Model: "m"}).ChooseReads(ctx, sampleInput())
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the call returned after %v, want within 2s", took)
	}
	if err == nil || err.Class != evidence.ClassTimeout {
		t.Errorf("err = %v, want timeout", err)
	}
}

func TestClientTokenFile(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"reads":[]}`, "stop"))
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{URL: srv.URL, Model: "m", TokenFile: path}
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err != nil {
		t.Fatal(err)
	}
	if got := rec.header.Load().(http.Header).Get("Authorization"); got != "Bearer first" {
		t.Errorf("Authorization = %q, want Bearer first", got)
	}
	if err := os.WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err != nil {
		t.Fatal(err)
	}
	if got := rec.header.Load().(http.Header).Get("Authorization"); got != "Bearer second" {
		t.Errorf("Authorization after the file changed = %q, want Bearer second", got)
	}

	c.TokenFile = filepath.Join(t.TempDir(), "absent")
	calls := rec.calls.Load()
	_, err := c.ChooseReads(context.Background(), sampleInput())
	if err == nil || err.Class != evidence.ClassUnreachable || rec.calls.Load() != calls {
		t.Errorf("missing token file: err = %v, calls %d → %d; want unreachable and no request", err, calls, rec.calls.Load())
	}
}

func TestClientIgnoresReasoningField(t *testing.T) {
	body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"{\"reads\":[\"worker.busy_workers\"]}",` +
		`"reasoning":"The user wants reads. I will pick one."},"finish_reason":"stop"}]}`
	srv, _ := serve(t, 200, body)
	reads, err := (&Client{URL: srv.URL, Model: "m"}).ChooseReads(context.Background(), sampleInput())
	if err != nil || !slices.Equal(reads, []string{"worker.busy_workers"}) {
		t.Errorf("reads %v, err %v", reads, err)
	}
}

func TestErrorString(t *testing.T) {
	e := &Error{Class: evidence.ClassTimeout, Detail: "context deadline exceeded"}
	if got := e.Error(); !strings.Contains(got, "timeout") || !strings.Contains(got, "context deadline exceeded") {
		t.Errorf("Error() = %q", got)
	}
}

// TestClientReportsUsage: the token counts a response carries are passed to
// OnUsage with the step, also when the answer then fails the checks; a
// response without usage reports nothing.
func TestClientReportsUsage(t *testing.T) {
	type report struct {
		step               string
		prompt, completion int
	}
	withUsage := func(content string) string {
		var body map[string]any
		if err := json.Unmarshal([]byte(completion(content, "stop")), &body); err != nil {
			t.Fatal(err)
		}
		body["usage"] = map[string]any{"prompt_tokens": 388, "completion_tokens": 1162, "total_tokens": 1550}
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var got []report
	record := func(step string, prompt, completion int) { got = append(got, report{step, prompt, completion}) }

	srv, _ := serve(t, 200, withUsage(`{"reads":["worker.busy_workers"]}`))
	c := &Client{URL: srv.URL, Model: "some-model", OnUsage: record}
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err != nil {
		t.Fatalf("ChooseReads: %v", err)
	}
	// Constructed: a read that was not offered fails the checks, after the
	// tokens were spent.
	srv, _ = serve(t, 200, withUsage(`{"reads":["not.offered"]}`))
	c.URL = srv.URL
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err == nil || err.Class != evidence.ClassBadResponse {
		t.Fatalf("ChooseReads of an unoffered read: %v, want bad_response", err)
	}
	srv, _ = serve(t, 200, withUsage(`{"hypotheses":[{"text":"Workers wait for the database.","evidence":["E1"]}]}`))
	c.URL = srv.URL
	if _, _, err := c.Explain(context.Background(), sampleInput()); err != nil {
		t.Fatalf("Explain: %v", err)
	}
	srv, _ = serve(t, 200, completion(`{"reads":[]}`, "stop"))
	c.URL = srv.URL
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err != nil {
		t.Fatalf("ChooseReads without usage: %v", err)
	}
	want := []report{{StepReads, 388, 1162}, {StepReads, 388, 1162}, {StepHypotheses, 388, 1162}}
	if !slices.Equal(got, want) {
		t.Errorf("usage reports = %+v, want %+v", got, want)
	}
}
