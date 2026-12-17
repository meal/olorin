package advisor

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/meal/olorin/internal/evidence"
)

// Server answers in this file are constructed, as in client_test.go: they
// are not a model's. Several cannot come from a server bound by the schema.

func TestPlan(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"reads":["queue.enqueue_rate","worker.busy_workers"],"done":false}`, "stop"))
	c := &Client{URL: srv.URL + "/v1/", Model: "some-model"}
	reads, done, err := c.Plan(context.Background(), sampleAgentInput())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !slices.Equal(reads, []string{"queue.enqueue_rate", "worker.busy_workers"}) || done {
		t.Errorf("reads = %v, done = %v; want the model's order and another round", reads, done)
	}
	if got := rec.path.Load(); got != "POST /v1/chat/completions" {
		t.Errorf("request = %v, want POST /v1/chat/completions", got)
	}
	want, berr := planRequest("some-model", "", sampleAgentInput())
	if berr != nil {
		t.Fatal(berr)
	}
	if got := rec.body.Load().([]byte); string(got) != string(want) {
		t.Errorf("request body differs from the built one:\n%s\n%s", got, want)
	}
}

func TestPlanDone(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		reads         []string
		done          bool
	}{
		{"reads and done", `{"reads":["worker.busy_workers"],"done":true}`, []string{"worker.busy_workers"}, true},
		{"nothing and done", `{"reads":[],"done":true}`, nil, true},
		// Another round would show the model exactly what it has seen.
		{"nothing, but not done", `{"reads":[],"done":false}`, nil, true},
		{"done first", `{"done":false,"reads":["worker.busy_workers"]}`, []string{"worker.busy_workers"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, 200, completion(tc.content, "stop"))
			reads, done, err := (&Client{URL: srv.URL, Model: "m"}).Plan(context.Background(), sampleAgentInput())
			if err != nil || !slices.Equal(reads, tc.reads) || done != tc.done {
				t.Errorf("reads %v, done %v, err %v; want %v, %v", reads, done, err, tc.reads, tc.done)
			}
		})
	}
}

func TestPlanMakesNoCallWithNothingToChoose(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"reads":[],"done":false}`, "stop"))
	c := &Client{URL: srv.URL, Model: "m"}
	nothingUnread := sampleAgentInput()
	nothingUnread.Unread = nil
	noReadLeft := sampleAgentInput()
	noReadLeft.MaxReads = 0
	for name, in := range map[string]AgentInput{"nothing unread": nothingUnread, "no read left": noReadLeft} {
		reads, done, err := c.Plan(context.Background(), in)
		if err != nil || len(reads) != 0 || !done {
			t.Errorf("%s: reads %v, done %v, err %v; want none, done", name, reads, done, err)
		}
	}
	if n := rec.calls.Load(); n != 0 {
		t.Errorf("%d calls, want none", n)
	}
}

func TestPlanRejections(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"an ID that was not offered", `{"reads":["queue.oldest_message_age"],"done":true}`},
		{"an ID that was read already", `{"reads":["database.pool_connections_in_use"],"done":true}`},
		{"a record ID", `{"reads":["E1"],"done":true}`},
		{"an ID twice", `{"reads":["worker.busy_workers","worker.busy_workers"],"done":true}`},
		{"an offered ID with a space", `{"reads":["worker.busy_workers "],"done":true}`},
		{"more than the round allows", `{"reads":["worker.busy_workers","queue.enqueue_rate","queue.dequeue_rate"],"done":true}`},
		{"no done", `{"reads":["worker.busy_workers"]}`},
		{"done null", `{"reads":["worker.busy_workers"],"done":null}`},
		{"done as text", `{"reads":["worker.busy_workers"],"done":"true"}`},
		{"no reads", `{"done":true}`},
		{"reads null", `{"reads":null,"done":true}`},
		{"reads of another shape", `{"reads":"worker.busy_workers","done":true}`},
		{"another field", `{"reads":[],"done":true,"query":"up"}`},
		{"trailing data", `{"reads":[],"done":true} {"reads":["worker.busy_workers"]}`},
		{"the two-step shape with text", `{"reads":[],"done":true,"hypotheses":[]}`},
		{"not JSON", `I would read worker.busy_workers`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, 200, completion(tc.content, "stop"))
			in := sampleAgentInput()
			in.Unread = append(in.Unread, evidence.Query{ID: "queue.dequeue_rate"})
			reads, done, err := (&Client{URL: srv.URL, Model: "m"}).Plan(context.Background(), in)
			if err == nil || err.Class != evidence.ClassBadResponse {
				t.Fatalf("reads %v, done %v, err %v; want bad_response", reads, done, err)
			}
			if len(reads) != 0 || done {
				t.Errorf("a refused answer still returns reads %v, done %v", reads, done)
			}
		})
	}
}

func TestPlanRefusesARoundOutsideTheRounds(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"reads":[],"done":true}`, "stop"))
	in := sampleAgentInput()
	in.Round = in.MaxRounds + 1
	_, _, err := (&Client{URL: srv.URL, Model: "m"}).Plan(context.Background(), in)
	if err == nil || err.Class != evidence.ClassBadResponse || rec.calls.Load() != 0 {
		t.Errorf("err %v, calls %d; want bad_response and no call", err, rec.calls.Load())
	}
}

func TestConclude(t *testing.T) {
	// The third hypothesis states a number, the fourth is one too many, the
	// second ruled-out explanation cites a record that was not measured:
	// constructed, the prompt and the schema forbid all three.
	content := `{"hypotheses":[` +
		`{"text":"The workers crash because they cannot reach the database.","evidence":["T4","L1"],"confidence":"high"},` +
		`{"text":"The reporting client holds most connections.","evidence":["E2"],"confidence":"low"},` +
		`{"text":"There were 14 restarts.","evidence":["T3"],"confidence":"high"},` +
		`{"text":"Something else.","evidence":["E1"],"confidence":"low"}],` +
		`"ruledOut":[{"text":"The autoscaler is not the cause.","evidence":["T1","T2"]},` +
		`{"text":"The events show nothing.","evidence":["T11"]}]}`
	srv, rec := serve(t, 200, completion(content, "stop"))
	got, err := (&Client{URL: srv.URL, Model: "some-model"}).Conclude(context.Background(), sampleAgentInput())
	if err != nil {
		t.Fatalf("Conclude: %v", err)
	}
	if len(got.Hypotheses) != 2 || len(got.RuledOut) != 1 || got.Dropped != 3 {
		t.Fatalf("conclusion = %+v; want two hypotheses, one ruled out, three dropped", got)
	}
	if h := got.Hypotheses[0]; h.Confidence != "high" || !slices.Equal(h.Evidence, []string{"T4", "L1"}) ||
		h.Text != "The workers crash because they cannot reach the database." {
		t.Errorf("first hypothesis = %+v", h)
	}
	if h := got.Hypotheses[1]; h.Confidence != "low" || !slices.Equal(h.Evidence, []string{"E2"}) {
		t.Errorf("second hypothesis = %+v", h)
	}
	if r := got.RuledOut[0]; r.Text != "The autoscaler is not the cause." || !slices.Equal(r.Evidence, []string{"T1", "T2"}) {
		t.Errorf("ruled out = %+v", r)
	}
	want, berr := concludeRequest("some-model", "", sampleAgentInput())
	if berr != nil {
		t.Fatal(berr)
	}
	if body := rec.body.Load().([]byte); string(body) != string(want) {
		t.Errorf("request body differs from the built one:\n%s\n%s", body, want)
	}
}

// TestConcludeDropsWhatFails: an entry that fails a check is dropped and
// counted; the call itself succeeds, as with a two-step hypothesis.
func TestConcludeDropsWhatFails(t *testing.T) {
	const good = `{"text":"The container crashes when it starts.","evidence":["T4"],"confidence":"medium"}`
	for _, tc := range []struct {
		name, hypotheses, ruledOut string
		kept, ruled, dropped       int
	}{
		{"all good", good, `{"text":"It is not the pool.","evidence":["E5"]}`, 1, 1, 0},
		{"no confidence", `{"text":"It crashes.","evidence":["T4"]}`, ``, 0, 0, 1},
		{"an unknown confidence", `{"text":"It crashes.","evidence":["T4"],"confidence":"certain"}`, ``, 0, 0, 1},
		{"a confidence null", `{"text":"It crashes.","evidence":["T4"],"confidence":null}`, ``, 0, 0, 1},
		{"an excerpt beyond those shown", `{"text":"It crashes.","evidence":["L3"],"confidence":"high"}`, ``, 0, 0, 1},
		{"a record that does not exist", `{"text":"It crashes.","evidence":["T5"],"confidence":"high"}`, ``, 0, 0, 1},
		{"a record twice", `{"text":"It crashes.","evidence":["T4","T4"],"confidence":"high"}`, ``, 0, 0, 1},
		{"a T record named but not cited", `{"text":"As T3 shows, it crashes.","evidence":["T4"],"confidence":"high"}`, ``, 0, 0, 1},
		{"an excerpt named but not cited", `{"text":"As L2 shows, it crashes.","evidence":["T4"],"confidence":"high"}`, ``, 0, 0, 1},
		{"a T record named and cited", `{"text":"As T4 shows, it crashes.","evidence":["T4"],"confidence":"high"}`, ``, 1, 0, 0},
		{"a ruled-out text with a number", good, `{"text":"Not the pool: 20 in use.","evidence":["E5"]}`, 1, 0, 1},
		{"a ruled-out text citing nothing", good, `{"text":"It is not the pool.","evidence":[]}`, 1, 0, 1},
		{"a fourth ruled-out explanation", good, strings.TrimSuffix(strings.Repeat(`{"text":"It is not the pool.","evidence":["E5"]},`, 4), ","), 1, 3, 1},
		{"a control character", `{"text":"It crashes.\u001b[31m","evidence":["T4"],"confidence":"high"}`, ``, 0, 0, 1},
		{"a bidi mark", `{"text":"It crashes.\u202e","evidence":["T4"],"confidence":"high"}`, ``, 0, 0, 1},
		{"a very long token", `{"text":"` + strings.Repeat("a", MaxText+1) + `","evidence":["T4"],"confidence":"high"}`, ``, 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, 200, completion(`{"hypotheses":[`+tc.hypotheses+`],"ruledOut":[`+tc.ruledOut+`]}`, "stop"))
			got, err := (&Client{URL: srv.URL, Model: "m"}).Conclude(context.Background(), sampleAgentInput())
			if err != nil {
				t.Fatalf("Conclude: %v", err)
			}
			if len(got.Hypotheses) != tc.kept || len(got.RuledOut) != tc.ruled || got.Dropped != tc.dropped {
				t.Errorf("kept %d, ruled out %d, dropped %d; want %d, %d, %d", len(got.Hypotheses), len(got.RuledOut), got.Dropped,
					tc.kept, tc.ruled, tc.dropped)
			}
		})
	}
}

// TestConcludeWithoutLogs: the excerpts are citeable only when the model was
// shown them.
func TestConcludeWithoutLogs(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"hypotheses":[{"text":"It crashes.","evidence":["L1"],"confidence":"high"}],"ruledOut":[]}`, "stop"))
	in := sampleAgentInput()
	in.Logs = nil
	got, err := (&Client{URL: srv.URL, Model: "m"}).Conclude(context.Background(), in)
	if err != nil || len(got.Hypotheses) != 0 || got.Dropped != 1 {
		t.Errorf("conclusion %+v, err %v; want the hypothesis dropped", got, err)
	}
	if body := string(rec.body.Load().([]byte)); strings.Contains(body, "L1") || strings.Contains(body, "panic:") {
		t.Error("the request shows or offers an excerpt although none was passed")
	}
}

func TestConcludeRejections(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"empty", `{}`},
		{"no ruledOut", `{"hypotheses":[{"text":"It crashes.","evidence":["T4"],"confidence":"high"}]}`},
		{"no hypotheses", `{"ruledOut":[]}`},
		{"hypotheses null", `{"hypotheses":null,"ruledOut":[]}`},
		{"ruledOut null", `{"hypotheses":[],"ruledOut":null}`},
		{"the two-step shape", `{"hypotheses":[{"text":"It crashes.","evidence":["T4"]}]}`},
		{"a hypothesis with another field", `{"hypotheses":[{"text":"x","evidence":["T4"],"confidence":"high","command":"kubectl delete"}],"ruledOut":[]}`},
		{"a ruled-out entry with a confidence", `{"hypotheses":[],"ruledOut":[{"text":"x","evidence":["T4"],"confidence":"high"}]}`},
		{"a confidence of another shape", `{"hypotheses":[{"text":"x","evidence":["T4"],"confidence":3}],"ruledOut":[]}`},
		{"evidence of another shape", `{"hypotheses":[{"text":"x","evidence":"T4","confidence":"high"}],"ruledOut":[]}`},
		{"another top-level field", `{"hypotheses":[],"ruledOut":[],"reads":["worker.busy_workers"]}`},
		{"trailing data", `{"hypotheses":[],"ruledOut":[]} x`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, 200, completion(tc.content, "stop"))
			got, err := (&Client{URL: srv.URL, Model: "m"}).Conclude(context.Background(), sampleAgentInput())
			if err == nil || err.Class != evidence.ClassBadResponse {
				t.Fatalf("conclusion %+v, err %v; want bad_response", got, err)
			}
			if len(got.Hypotheses) != 0 || len(got.RuledOut) != 0 || got.Dropped != 0 {
				t.Errorf("a refused answer still returns %+v", got)
			}
		})
	}
}

func TestConcludeWithoutAvailableRecordsMakesNoCall(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"hypotheses":[],"ruledOut":[]}`, "stop"))
	in := sampleAgentInput()
	in.Evidence = []evidence.Evidence{
		{ID: "E1", QueryID: "queue.oldest_message_age", State: evidence.StateMissing, Unit: "s"},
		{ID: "T1", QueryID: "triage.replicas_desired", State: evidence.StateError, ErrorClass: evidence.ClassForbidden, Unit: "replicas"},
	}
	got, err := (&Client{URL: srv.URL, Model: "m"}).Conclude(context.Background(), in)
	if err != nil || len(got.Hypotheses) != 0 || len(got.RuledOut) != 0 || got.Dropped != 0 || rec.calls.Load() != 0 {
		t.Errorf("conclusion %+v, err %v, calls %d; want nothing", got, err, rec.calls.Load())
	}
}

func TestAnswer(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"answer":"They cannot reach the database, so they exit and are restarted.","evidence":["T4","L1"]}`, "stop"))
	got, err := (&Client{URL: srv.URL, Model: "some-model"}).Answer(context.Background(), sampleAgentInput(), "  Why do the workers\nkeep restarting? ")
	if err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if got.Text != "They cannot reach the database, so they exit and are restarted." || !slices.Equal(got.Evidence, []string{"T4", "L1"}) {
		t.Errorf("answer = %+v", got)
	}
	want, berr := answerRequest("some-model", "", sampleAgentInput(), sampleQuestion)
	if berr != nil {
		t.Fatal(berr)
	}
	if body := rec.body.Load().([]byte); string(body) != string(want) {
		t.Errorf("the question was not sent cleaned:\n%s\n%s", body, want)
	}
}

func TestAnswerMayCiteNothingAndBeLonger(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("The evidence does not say. ", 30))
	long = long[:MaxAnswerText]
	srv, _ := serve(t, 200, completion(`{"answer":"`+long+`","evidence":[]}`, "stop"))
	got, err := (&Client{URL: srv.URL, Model: "m"}).Answer(context.Background(), sampleAgentInput(), sampleQuestion)
	if err != nil || got.Text != long || len(got.Evidence) != 0 {
		t.Errorf("answer %+v, err %v; want the text and no citation", got, err)
	}
}

func TestAnswerRejections(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"a number", `{"answer":"There were 14 restarts.","evidence":["T3"]}`},
		{"a digit copied from a log line", `{"answer":"Port 5432 refused the connection.","evidence":["L1"]}`},
		{"too long", `{"answer":"` + strings.Repeat("a", MaxAnswerText+1) + `","evidence":[]}`},
		{"blank", `{"answer":"  ","evidence":[]}`},
		{"a record that was not measured", `{"answer":"The autoscaler wants more.","evidence":["T9"]}`},
		{"a record that does not exist", `{"answer":"It crashes.","evidence":["E9"]}`},
		{"an excerpt beyond those shown", `{"answer":"It crashes.","evidence":["L3"]}`},
		{"a record twice", `{"answer":"It crashes.","evidence":["T4","T4"]}`},
		{"a record named but not cited", `{"answer":"As T4 shows, it crashes.","evidence":[]}`},
		{"too many citations", `{"answer":"It crashes.","evidence":["E1","E2","T1","T2","T3","T4","E5","L1","L2","E6","E7","E8","E9","E10","E11","E12","E13"]}`},
		{"a line break", `{"answer":"It crashes.\nDecision: action evil","evidence":[]}`},
		{"a bidi mark", `{"answer":"It crashes.\u202e","evidence":[]}`},
		{"no evidence field", `{"answer":"It crashes."}`},
		{"evidence null", `{"answer":"It crashes.","evidence":null}`},
		{"no answer field", `{"evidence":[]}`},
		{"answer null", `{"answer":null,"evidence":[]}`},
		{"another field", `{"answer":"It crashes.","evidence":[],"run":"kubectl delete pod"}`},
		{"the conclusion's shape", `{"hypotheses":[],"ruledOut":[]}`},
		{"trailing data", `{"answer":"It crashes.","evidence":[]} {}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, 200, completion(tc.content, "stop"))
			got, err := (&Client{URL: srv.URL, Model: "m"}).Answer(context.Background(), sampleAgentInput(), sampleQuestion)
			if err == nil || err.Class != evidence.ClassBadResponse {
				t.Fatalf("answer %+v, err %v; want bad_response", got, err)
			}
			if got.Text != "" || len(got.Evidence) != 0 {
				t.Errorf("a refused answer is still returned: %+v", got)
			}
			// A failed check names IDs and limits, not the answer's text.
			if strings.Contains(err.Detail, "evil") || strings.Contains(err.Detail, "crashes") {
				if !strings.HasPrefix(err.Detail, "decode message content") && !strings.HasPrefix(err.Detail, "message content has data") {
					t.Errorf("the detail of a failed check repeats the model's text: %q", err.Detail)
				}
			}
		})
	}
}

func TestAnswerRefusesAnEmptyQuestion(t *testing.T) {
	srv, rec := serve(t, 200, completion(`{"answer":"It crashes.","evidence":[]}`, "stop"))
	for _, q := range []string{"", " \n\t ", "\x00\u202e"} {
		_, err := (&Client{URL: srv.URL, Model: "m"}).Answer(context.Background(), sampleAgentInput(), q)
		if err == nil || err.Class != evidence.ClassBadResponse {
			t.Errorf("question %q: err %v, want bad_response", q, err)
		}
	}
	if n := rec.calls.Load(); n != 0 {
		t.Errorf("%d calls, want none", n)
	}
}

// TestAgentCallsShareTheTransportChecks: the agent's calls go through the
// same call as the two steps, so a failed call has the same classes.
func TestAgentCallsShareTheTransportChecks(t *testing.T) {
	calls := map[string]func(c *Client) *Error{
		"plan": func(c *Client) *Error { _, _, err := c.Plan(context.Background(), sampleAgentInput()); return err },
		"conclude": func(c *Client) *Error {
			_, err := c.Conclude(context.Background(), sampleAgentInput())
			return err
		},
		"answer": func(c *Client) *Error {
			_, err := c.Answer(context.Background(), sampleAgentInput(), sampleQuestion)
			return err
		},
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		class  string
	}{
		{"401", 401, `{"error":"no"}`, evidence.ClassForbidden},
		{"500", 500, "boom", evidence.ClassBadResponse},
		{"finish_reason length", 200, completion(`{"reads":[],"done":true}`, "length"), evidence.ClassBadResponse},
		{"no choices", 200, `{"choices":[]}`, evidence.ClassBadResponse},
	} {
		srv, _ := serve(t, tc.status, tc.body)
		for name, call := range calls {
			if err := call(&Client{URL: srv.URL, Model: "m"}); err == nil || err.Class != tc.class {
				t.Errorf("%s, %s: err %v, want %s", tc.name, name, err, tc.class)
			}
		}
	}
}

// TestAgentSendsItsReasoningAndReportsUsage: every call of the agent carries
// Reasoning.Agent, never the two steps' efforts, and reports its tokens under
// its own step.
func TestAgentSendsItsReasoningAndReportsUsage(t *testing.T) {
	usage := `,"usage":{"prompt_tokens":7,"completion_tokens":3}}`
	withUsage := func(content string) string { return strings.TrimSuffix(completion(content, "stop"), "}") + usage }
	for _, tc := range []struct {
		step, content string
		call          func(c *Client) *Error
	}{
		{StepPlan, `{"reads":[],"done":true}`, func(c *Client) *Error {
			_, _, err := c.Plan(context.Background(), sampleAgentInput())
			return err
		}},
		{StepConclude, `{"hypotheses":[],"ruledOut":[]}`, func(c *Client) *Error {
			_, err := c.Conclude(context.Background(), sampleAgentInput())
			return err
		}},
		{StepAnswer, `{"answer":"It crashes.","evidence":[]}`, func(c *Client) *Error {
			_, err := c.Answer(context.Background(), sampleAgentInput(), sampleQuestion)
			return err
		}},
	} {
		srv, rec := serve(t, 200, withUsage(tc.content))
		var steps []string
		c := &Client{URL: srv.URL, Model: "m", Reasoning: Reasoning{Reads: "high", Hypotheses: "medium", Agent: "low"},
			OnUsage: func(step string, prompt, completion int) {
				if prompt != 7 || completion != 3 {
					t.Errorf("%s: usage %d, %d", step, prompt, completion)
				}
				steps = append(steps, step)
			}}
		if err := tc.call(c); err != nil {
			t.Fatalf("%s: %v", tc.step, err)
		}
		d := decode(t, rec.body.Load().([]byte))
		if d.ReasoningEffort == nil || *d.ReasoningEffort != "low" {
			t.Errorf("%s: reasoning_effort = %v, want low", tc.step, d.ReasoningEffort)
		}
		if d.ResponseFormat.JSONSchema.Name != tc.step || !d.ResponseFormat.JSONSchema.Strict {
			t.Errorf("%s: schema name %q, strict %v", tc.step, d.ResponseFormat.JSONSchema.Name, d.ResponseFormat.JSONSchema.Strict)
		}
		if !slices.Equal(steps, []string{tc.step}) {
			t.Errorf("usage reported for %v, want %s", steps, tc.step)
		}

		// Without Reasoning.Agent the field is left out, whatever the two
		// steps are configured with.
		c.Reasoning.Agent = ""
		if err := tc.call(c); err != nil {
			t.Fatalf("%s: %v", tc.step, err)
		}
		if strings.Contains(string(rec.body.Load().([]byte)), "reasoning_effort") {
			t.Errorf("%s: reasoning_effort sent although the agent has none", tc.step)
		}
	}
}

// tlsModel is a scripted server behind TLS with a certificate no system
// authority has signed, and that certificate in a PEM file.
func tlsModel(t *testing.T) (srv *httptest.Server, caFile string, calls func() int32) {
	t.Helper()
	rec := &recorder{}
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rec.calls.Add(1)
		_, _ = w.Write([]byte(completion(`{"reads":["worker.busy_workers"]}`, "stop")))
	}))
	t.Cleanup(srv.Close)
	caFile = filepath.Join(t.TempDir(), "ca.crt")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, block, 0o600); err != nil {
		t.Fatal(err)
	}
	return srv, caFile, rec.calls.Load
}

func TestClientCAFile(t *testing.T) {
	srv, caFile, calls := tlsModel(t)

	// Without the file the server's certificate is signed by nobody known.
	_, err := (&Client{URL: srv.URL, Model: "m"}).ChooseReads(context.Background(), sampleInput())
	if err == nil || err.Class != evidence.ClassUnreachable || calls() != 0 {
		t.Fatalf("without a CA file: err %v, calls %d; want unreachable", err, calls())
	}
	if strings.Contains(err.Detail, strings.TrimPrefix(srv.URL, "https://")) {
		t.Errorf("detail %q names the server", err.Detail)
	}

	c := &Client{URL: srv.URL, Model: "m", CAFile: caFile}
	reads, err := c.ChooseReads(context.Background(), sampleInput())
	if err != nil || !slices.Equal(reads, []string{"worker.busy_workers"}) {
		t.Fatalf("with the CA file: reads %v, err %v", reads, err)
	}
	// The agent's calls use it too: one call path.
	if _, _, err := c.Plan(context.Background(), sampleAgentInput()); err == nil || err.Class != evidence.ClassBadResponse {
		t.Errorf("Plan over TLS: err %v, want the scripted answer refused as bad_response (no done)", err)
	}
	if calls() != 2 {
		t.Errorf("%d calls reached the server, want 2", calls())
	}
}

func TestClientCAFileIsBuiltOncePerPath(t *testing.T) {
	_, caFile, _ := tlsModel(t)
	first, err := caTransport(caFile)
	if err != nil {
		t.Fatal(err)
	}
	second, err := caTransport(caFile)
	if err != nil || first != second {
		t.Errorf("a second transport was built for the same path (err %v)", err)
	}
	if first.TLSClientConfig == nil || first.TLSClientConfig.RootCAs == nil {
		t.Error("the transport has no authorities of its own")
	}
	_, otherFile, _ := tlsModel(t)
	other, err := caTransport(otherFile)
	if err != nil || other == first {
		t.Errorf("another path shares the transport (err %v)", err)
	}
}

func TestClientCAFileFailures(t *testing.T) {
	srv, caFile, calls := tlsModel(t)
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.crt")
	garbage := filepath.Join(dir, "garbage.crt")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(garbage, []byte("-----BEGIN CERTIFICATE-----\nnot a certificate\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"a file that does not exist": filepath.Join(dir, "missing.crt"), "an empty file": empty,
		"a file without a certificate": garbage} {
		_, err := (&Client{URL: srv.URL, Model: "m", CAFile: path}).ChooseReads(context.Background(), sampleInput())
		if err == nil || err.Class != evidence.ClassUnreachable {
			t.Errorf("%s: err %v, want unreachable", name, err)
		}
	}
	if calls() != 0 {
		t.Errorf("%d calls were made without usable authorities", calls())
	}

	// A failure is not kept: once the file is there, the next call reads it.
	late := filepath.Join(dir, "late.crt")
	c := &Client{URL: srv.URL, Model: "m", CAFile: late}
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err == nil || err.Class != evidence.ClassUnreachable {
		t.Fatalf("before the file exists: err %v, want unreachable", err)
	}
	pemBytes, rerr := os.ReadFile(caFile)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if err := os.WriteFile(late, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err != nil {
		t.Errorf("after the file appeared: %v", err)
	}
}

// TestClientCAFileIsIgnoredWithACallersClient: the caller's client decides
// what it trusts; the file is not even read.
func TestClientCAFileIsIgnoredWithACallersClient(t *testing.T) {
	srv, _, _ := tlsModel(t)
	c := &Client{URL: srv.URL, Model: "m", CAFile: filepath.Join(t.TempDir(), "missing.crt"), HTTP: srv.Client()}
	if _, err := c.ChooseReads(context.Background(), sampleInput()); err != nil {
		t.Errorf("with a caller's client: %v", err)
	}
}

// TestClientCAFileDoesNotFollowRedirects: the transport of a CA file is used
// with the same redirect rule as every other client.
func TestClientCAFileDoesNotFollowRedirects(t *testing.T) {
	target, _, calls := tlsModel(t)
	redirect := httptest.NewTLSServer(http.RedirectHandler(target.URL+"/chat/completions", http.StatusFound))
	t.Cleanup(redirect.Close)
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: redirect.Certificate().Raw})
	if err := os.WriteFile(caFile, block, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := (&Client{URL: redirect.URL, Model: "m", CAFile: caFile}).ChooseReads(context.Background(), sampleInput())
	if err == nil || err.Class != evidence.ClassBadResponse || calls() != 0 {
		t.Errorf("err %v, target calls %d; want bad_response and no call", err, calls())
	}
}
