package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/slack"
)

func TestRunUsageErrors(t *testing.T) {
	t.Setenv("DEMO_BACKEND", "")
	t.Setenv("HOSTNAME", "")
	t.Setenv("DEMO_FAIL", "")
	const badSetting = "--fail (or $DEMO_FAIL) must be the name of a setting"
	tests := []struct {
		name string
		args []string
		want string // fragment of the message before the usage text
	}{
		{"no command", nil, "usage: demo backend"},
		{"unknown command", []string{"nope"}, `unknown command "nope"`},
		{"unknown flag", []string{"backend", "--nope"}, "flag provided but not defined: -nope"},
		{"flag of another role", []string{"backend", "--rate", "5"}, "flag provided but not defined: -rate"},
		{"worker without backend", []string{"worker", "--id", "w"}, "--backend (or $DEMO_BACKEND) must be an http(s) URL"},
		{"producer without backend", []string{"producer"}, "--backend (or $DEMO_BACKEND) must be an http(s) URL"},
		{"reporting without backend", []string{"reporting"}, "--backend (or $DEMO_BACKEND) must be an http(s) URL"},
		{"backend that is not a URL", []string{"producer", "--backend", "backend:8080"}, "must be an http(s) URL"},
		{"worker without id", []string{"worker", "--backend", "http://b"}, "--id (or $HOSTNAME) is required"},
		{"bad rate", []string{"producer", "--backend", "http://b", "--rate", "0"}, "--rate must be positive"},
		{"bad connections", []string{"reporting", "--backend", "http://b", "--connections", "-1"}, "--connections must be positive"},
		{"bad pool size", []string{"backend", "--pool-size", "0"}, "--pool-size must be positive"},
		{"stray argument", []string{"backend", "extra"}, `unexpected argument "extra"`},
		{"capture without url", []string{"advisor-capture", "--model", "m", "--scenarios", "s", "--out", "o"}, "--url: "},
		{"capture with a bad url", []string{"advisor-capture", "--url", "model:11434", "--model", "m", "--scenarios", "s", "--out", "o"}, "--url: "},
		{"capture with an empty query", []string{"advisor-capture", "--url", "http://m/v1?", "--model", "m", "--scenarios", "s", "--out", "o"}, "--url: "},
		{"capture without model", []string{"advisor-capture", "--url", "http://m", "--scenarios", "s", "--out", "o"}, "--model is required"},
		{"capture without scenarios", []string{"advisor-capture", "--url", "http://m", "--model", "m", "--out", "o"}, "--scenarios and --out are required"},
		{"capture without out", []string{"advisor-capture", "--url", "http://m", "--model", "m", "--scenarios", "s"}, "--scenarios and --out are required"},
		{"capture with a bad reasoning level", []string{"advisor-capture", "--url", "http://m", "--model", "m", "--scenarios", "s", "--out", "o", "--reasoning-reads", "Low"}, "--reasoning-reads"},
		{"capture with a bad agent reasoning level", []string{"advisor-capture", "--url", "http://m", "--model", "m", "--scenarios", "s", "--out", "o", "--reasoning-agent", "Low"}, "--reasoning-agent"},
		{"replay without recordings", []string{"advisor-replay"}, "--recordings is required"},
		{"flag of replay on backend", []string{"backend", "--recordings", "r"}, "flag provided but not defined: -recordings"},
		{"flag of capture on replay", []string{"advisor-replay", "--model", "m"}, "flag provided but not defined: -model"},
		{"flag of capture on backend", []string{"backend", "--model", "m"}, "flag provided but not defined: -model"},
		{"slack fake without token", []string{"slack-fake", "--channel", "C0123456789"}, "--token and --channel are required"},
		{"slack fake without channel", []string{"slack-fake", "--token", "t"}, "--token and --channel are required"},
		{"flag of replay on slack fake", []string{"slack-fake", "--recordings", "r"}, "flag provided but not defined: -recordings"},
		{"crasher with a setting in lower case", []string{"crasher", "--fail", "database_url"}, badSetting},
		{"crasher with a setting that starts with a digit", []string{"crasher", "--fail", "9LIVES"}, badSetting},
		{"crasher with a setting and its value", []string{"crasher", "--fail", "DATABASE_URL=postgres://db/app"}, badSetting},
		{"crasher with a setting of 64 characters", []string{"crasher", "--fail", strings.Repeat("A", 64)}, badSetting},
		{"crasher with a stray argument", []string{"crasher", "DATABASE_URL"}, `unexpected argument "DATABASE_URL"`},
		{"flag of worker on crasher", []string{"crasher", "--backend", "http://b"}, "flag provided but not defined: -backend"},
		{"flag of crasher on backend", []string{"backend", "--fail", "DATABASE_URL"}, "flag provided but not defined: -fail"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := runContext(context.Background(), tt.args, &stderr); code != 2 {
				t.Fatalf("exit code %d, want 2; stderr:\n%s", code, stderr.String())
			}
			out := stderr.String()
			if !strings.Contains(out, tt.want) {
				t.Errorf("stderr lacks %q:\n%s", tt.want, out)
			}
			if !strings.Contains(out, "usage: demo backend") {
				t.Errorf("stderr lacks the usage text:\n%s", out)
			}
		})
	}
}

func TestBackendFromEnvironment(t *testing.T) {
	// $DEMO_BACKEND and $HOSTNAME supply the defaults: a cancelled context
	// ends the role cleanly with exit code 0.
	t.Setenv("DEMO_BACKEND", "http://127.0.0.1:1")
	t.Setenv("HOSTNAME", "pod-1")
	for _, role := range []string{"worker", "producer", "reporting"} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var stderr bytes.Buffer
		if code := runContext(ctx, []string{role}, &stderr); code != 0 {
			t.Errorf("%s: exit code %d, want 0; stderr:\n%s", role, code, stderr.String())
		}
	}
}

func TestBackendServesAndStopsOnSIGTERM(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	var stderr bytes.Buffer
	code := make(chan int, 1)
	go func() { code <- run([]string{"backend", "--listen", addr, "--pool-size", "3"}, &stderr) }()

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend did not come up: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// a request blocked in the backend must not hold up the shutdown
	blocked := make(chan struct{})
	go func() {
		defer close(blocked)
		resp, err := http.Post("http://"+addr+"/dequeue?worker=w&wait=30s", "", nil)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	time.Sleep(200 * time.Millisecond)

	begin := time.Now()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("exit code %d, want 0; stderr:\n%s", c, stderr.String())
		}
		if d := time.Since(begin); d > 5*time.Second {
			t.Fatalf("shutdown took %v, want at most 5s", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("backend did not stop after SIGTERM")
	}
	<-blocked
}

// agentAnswer is a constructed, schema-valid answer to a request of the
// agent, told by the schema's properties: no reads and done, one hypothesis
// citing T4 with nothing ruled out, or an answer citing L1 (the committed
// agent scenario has both records). ok is false for a two-step request.
func agentAnswer(body []byte) (content string, ok bool) {
	var req struct {
		ResponseFormat struct {
			JSONSchema struct {
				Schema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", false
	}
	props := req.ResponseFormat.JSONSchema.Schema.Properties
	switch {
	case props["done"] != nil:
		return `{"reads":[],"done":true}`, true
	case props["ruledOut"] != nil:
		return `{"hypotheses":[{"text":"The containers crash when they start.","evidence":["T4"],"confidence":"medium"}],"ruledOut":[]}`, true
	case props["answer"] != nil:
		return `{"answer":"They exit when they start.","evidence":["L1"]}`, true
	}
	return "", false
}

// completion wraps content as a chat completion.
func completion(content string) []byte {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}}})
	return b
}

// TestAdvisorCapture runs the capture role against a local server that
// answers with constructed, schema-valid content: no reads, and one
// hypothesis citing the first record the request offers; for the scenario
// with an agent block, the agent's answers (agentAnswer).
func TestAdvisorCapture(t *testing.T) {
	firstID := regexp.MustCompile(`"enum":\["(E[0-9]+)"`)
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		auth.Store(r.Header.Get("Authorization"))
		content, ok := agentAnswer(body)
		if !ok {
			content = `{"reads":[]}`
			if m := firstID.FindSubmatch(body); m != nil {
				content = `{"hypotheses":[{"text":"Workers wait.","evidence":["` + string(m[1]) + `"]}]}`
			}
		}
		_, _ = w.Write(completion(content))
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	var stderr bytes.Buffer
	code := runContext(context.Background(), []string{"advisor-capture", "--url", srv.URL + "/v1", "--model", "some-model",
		"--token-file", token, "--reasoning-reads", "low", "--reasoning-hypotheses", "medium",
		"--scenarios", "../../testdata/advisor/scenarios", "--out", out}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d; stderr:\n%s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), srv.URL) || strings.Contains(stderr.String(), "secret") {
		t.Errorf("stderr names the server or the token:\n%s", stderr.String())
	}
	for _, line := range []string{"a-scale reads: chose none\n", "a-scale hypotheses: kept 1, dropped 0\n",
		"e-crashloop plan-1: chose none, done\n", "e-crashloop conclude: kept 1, ruled out 0, dropped 0\n",
		"e-crashloop answer: answered, citing L1\n",
		"no-procedure hypotheses: skipped, no record is available\n"} {
		if !strings.Contains(stderr.String(), line) {
			t.Errorf("stderr lacks %q:\n%s", line, stderr.String())
		}
	}
	if got := auth.Load(); got != "Bearer secret" {
		t.Errorf("Authorization = %v", got)
	}
	// No reads were chosen, so no-procedure has nothing to explain.
	var names []string
	entries, _ := os.ReadDir(out)
	for _, e := range entries {
		names = append(names, e.Name())
		data, err := os.ReadFile(filepath.Join(out, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), srv.URL) || strings.Contains(string(data), "secret") {
			t.Errorf("%s names the server or the token", e.Name())
		}
	}
	// The scenario with an agent block gets the agent's calls and neither of
	// the two steps.
	want := []string{"a-scale.hypotheses.json", "a-scale.reads.json", "b-pool.hypotheses.json", "b-pool.reads.json",
		"c-prometheus-down.hypotheses.json", "c-prometheus-down.reads.json",
		"e-crashloop.answer.json", "e-crashloop.conclude.json", "e-crashloop.plan-1.json", "no-procedure.reads.json"}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Errorf("files = %v, want %v", names, want)
	}
	data, err := os.ReadFile(filepath.Join(out, "a-scale.reads.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"reasoning_effort": "low"`) || !strings.Contains(string(data), `"model": "some-model"`) {
		t.Errorf("a-scale.reads.json lacks the configured model or reasoning:\n%s", data)
	}
}

// TestAdvisorCaptureAgentOnly: with --agent-only the role records the calls
// of the scenarios that have an agent block, with --reasoning-agent as their
// reasoning effort, and leaves the two-step recordings in --out as they are.
func TestAdvisorCaptureAgentOnly(t *testing.T) {
	const recordings = "../../testdata/advisor/recordings"
	// --out already holds the committed two-step recordings.
	out := t.TempDir()
	committed := map[string][]byte{}
	recorded, err := os.ReadDir(recordings)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range recorded {
		if !strings.HasSuffix(e.Name(), ".reads.json") && !strings.HasSuffix(e.Name(), ".hypotheses.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(recordings, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		committed[e.Name()] = data
		if err := os.WriteFile(filepath.Join(out, e.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if len(committed) != 8 {
		t.Fatalf("%d committed two-step recordings, want 8", len(committed))
	}

	// The server answers the agent's three requests and fails any other.
	var twoStep atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		content, ok := agentAnswer(body)
		if !ok {
			twoStep.Add(1)
			http.Error(w, "a two-step request", http.StatusTeapot)
			return
		}
		_, _ = w.Write(completion(content))
	}))
	defer srv.Close()

	var stderr bytes.Buffer
	code := runContext(context.Background(), []string{"advisor-capture", "--url", srv.URL + "/v1", "--model", "some-model",
		"--agent-only", "--reasoning-agent", "low", "--reasoning-reads", "high",
		"--scenarios", "../../testdata/advisor/scenarios", "--out", out}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d; stderr:\n%s", code, stderr.String())
	}
	if n := twoStep.Load(); n != 0 {
		t.Errorf("%d two-step calls were made with --agent-only", n)
	}
	wantReport := "e-crashloop plan-1: chose none, done\ne-crashloop conclude: kept 1, ruled out 0, dropped 0\n" +
		"e-crashloop answer: answered, citing L1\n"
	if !strings.HasPrefix(stderr.String(), wantReport) || strings.Contains(stderr.String(), "a-scale") {
		t.Errorf("stderr:\n%s\nwant it to start with:\n%s", stderr.String(), wantReport)
	}
	entries, _ := os.ReadDir(out)
	var added []string
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(out, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		was, ok := committed[e.Name()]
		if !ok {
			added = append(added, e.Name())
			if !strings.Contains(string(data), `"reasoning_effort": "low"`) {
				t.Errorf("%s was not sent with the agent's reasoning effort:\n%s", e.Name(), data)
			}
			continue
		}
		if !bytes.Equal(data, was) {
			t.Errorf("%s was rewritten", e.Name())
		}
	}
	want := []string{"e-crashloop.answer.json", "e-crashloop.conclude.json", "e-crashloop.plan-1.json"}
	if !slices.Equal(added, want) {
		t.Errorf("new files = %v, want %v", added, want)
	}
	// What the directory now holds is served as one set of recordings.
	if _, err := advisor.LoadRecordings(out); err != nil {
		t.Errorf("LoadRecordings: %v", err)
	}
}

func TestAdvisorCaptureFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such model", http.StatusNotFound)
	}))
	defer srv.Close()
	var stderr bytes.Buffer
	code := runContext(context.Background(), []string{"advisor-capture", "--url", srv.URL, "--model", "m",
		"--scenarios", "../../testdata/advisor/scenarios", "--out", t.TempDir()}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "bad_response") || strings.Contains(stderr.String(), srv.URL) {
		t.Errorf("exit code %d, stderr:\n%s\nwant 1 and a bad_response error without the address", code, stderr.String())
	}
}

// lineSignal is a stderr that closes ready once it has seen the line saying
// where the role listens.
type lineSignal struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	ready chan struct{}
	done  bool
}

func (l *lineSignal) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	if !l.done && strings.Contains(l.buf.String(), "listening on ") && strings.HasSuffix(l.buf.String(), "\n") {
		l.done = true
		close(l.ready)
	}
	return len(p), nil
}

func (l *lineSignal) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestAdvisorReplay starts the replay role on port 0 and asks it, with a
// real client, for the answers recorded for each scenario.
func TestAdvisorReplay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := &lineSignal{ready: make(chan struct{})}
	code := make(chan int, 1)
	go func() {
		code <- runContext(ctx, []string{"advisor-replay", "--listen", "127.0.0.1:0", "--recordings", "../../testdata/advisor/recordings"}, stderr)
	}()
	select {
	case <-stderr.ready:
	case c := <-code:
		t.Fatalf("the role ended with exit code %d; stderr:\n%s", c, stderr.String())
	case <-time.After(15 * time.Second):
		t.Fatalf("the role did not start; stderr:\n%s", stderr.String())
	}
	m := regexp.MustCompile(`listening on (\S+) with 11 recordings`).FindStringSubmatch(stderr.String())
	if m == nil {
		t.Fatalf("stderr does not name the address and the recordings:\n%s", stderr.String())
	}
	base := "http://" + m[1]

	resp, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("/healthz: status %d", resp.StatusCode)
	}

	// The scenario no-procedure: the model chose four reads.
	in := advisor.Input{
		Alert:    advisor.Alert{Name: "QueueConsumerLagHigh", Service: "demo-worker", Environment: "staging"},
		Decision: "none",
		Unread: []evidence.Query{{ID: "queue.oldest_message_age", Description: "Oldest message age"},
			{ID: "worker.ready_replicas", Description: "Ready worker replicas"},
			{ID: "queue.enqueue_rate", Description: "Average enqueue rate"},
			{ID: "queue.dequeue_rate", Description: "Average dequeue rate"},
			{ID: "database.connection_wait_p95", Description: "Database connection wait"}},
		MaxReads: 4,
	}
	reads, aerr := (&advisor.Client{URL: base, Model: "m"}).ChooseReads(context.Background(), in)
	if aerr != nil {
		t.Fatalf("ChooseReads: %v", aerr)
	}
	if strings.Join(reads, " ") != "worker.ready_replicas queue.enqueue_rate queue.dequeue_rate database.connection_wait_p95" {
		t.Errorf("reads = %v", reads)
	}

	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Errorf("exit code %d, want 0; stderr:\n%s", c, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the role did not stop")
	}
}

func TestAdvisorReplayFails(t *testing.T) {
	var stderr bytes.Buffer
	code := runContext(context.Background(), []string{"advisor-replay", "--recordings", t.TempDir()}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "no recordings") {
		t.Errorf("exit code %d, stderr:\n%s\nwant 1 and a no-recordings error", code, stderr.String())
	}
	stderr.Reset()
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	code = runContext(context.Background(), []string{"advisor-replay", "--listen", held.Addr().String(), "--recordings", "../../testdata/advisor/recordings"}, &stderr)
	if code != 1 {
		t.Errorf("a bad listen address: exit code %d, want 1; stderr:\n%s", code, stderr.String())
	}
}

// TestSlackFake starts the slack-fake role on port 0, posts to it with the
// real client and reads the message back from /messages.
func TestSlackFake(t *testing.T) {
	const token = "xoxb-demo-token"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := &lineSignal{ready: make(chan struct{})}
	code := make(chan int, 1)
	go func() {
		code <- runContext(ctx, []string{"slack-fake", "--listen", "127.0.0.1:0", "--token", token, "--channel", "C0123456789"}, stderr)
	}()
	select {
	case <-stderr.ready:
	case c := <-code:
		t.Fatalf("the role ended with exit code %d; stderr:\n%s", c, stderr.String())
	case <-time.After(15 * time.Second):
		t.Fatalf("the role did not start; stderr:\n%s", stderr.String())
	}
	m := regexp.MustCompile(`slack-fake listening on (\S+) for channel C0123456789\n`).FindStringSubmatch(stderr.String())
	if m == nil {
		t.Fatalf("stderr does not name the address and the channel:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), token) {
		t.Error("stderr holds the token")
	}
	base := "http://" + m[1]

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &slack.Client{APIURL: base, TokenFile: tokenFile}
	ts, err := c.Post(context.Background(), "C0123456789", slack.Message{Text: "Firing: demo"})
	if err != nil {
		t.Fatalf("Post: %v", err)
	}

	resp, err := http.Get(base + "/messages")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Calls    int `json:"calls"`
		Messages []struct {
			TS   string `json:"ts"`
			Text string `json:"text"`
		} `json:"messages"`
	}
	err = json.NewDecoder(resp.Body).Decode(&got)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got.Calls != 1 || len(got.Messages) != 1 || got.Messages[0].TS != ts || got.Messages[0].Text != "Firing: demo" {
		t.Errorf("/messages = %+v", got)
	}

	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Errorf("exit code %d, want 0; stderr:\n%s", c, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the role did not stop")
	}
}

func TestSlackFakeFails(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	var stderr bytes.Buffer
	code := runContext(context.Background(), []string{"slack-fake", "--listen", held.Addr().String(), "--token", "t", "--channel", "C0123456789"}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "demo: slack-fake: ") {
		t.Errorf("a bad listen address: exit code %d, want 1; stderr:\n%s", code, stderr.String())
	}
}

// logBuffer collects what a role logs and can be read while the role runs.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// captureLog collects, for the rest of the test, what the roles log, in the
// format a pod's log has: the command installs no slog handler, and neither
// does a test of this package, so slog writes through the log package.
func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	old := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(old) })
	return logs
}

// logStamp is the timestamp that starts every line of the role's log.
var logStamp = regexp.MustCompile(`(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// crashLog is what the crasher prints when DATABASE_URL is the setting it
// misses, each line without its timestamp.
const crashLog = `INFO starting
INFO loading configuration
ERROR configuration is incomplete missing=DATABASE_URL
ERROR cannot start err="required setting DATABASE_URL is not set"
`

// TestCrasherFails: told which setting is missing, by the flag or by
// $DEMO_FAIL, the crasher logs the same start-up failure every time, and
// nothing else, and exits with status 1.
func TestCrasherFails(t *testing.T) {
	tests := []struct {
		name string
		env  string
		args []string
	}{
		{"by the flag", "", []string{"crasher", "--fail", "DATABASE_URL"}},
		{"by the environment", "DATABASE_URL", []string{"crasher"}},
		{"by the flag, over the environment", "REDIS_URL", []string{"crasher", "--fail=DATABASE_URL"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEMO_FAIL", tt.env)
			logs := captureLog(t)
			var stderr bytes.Buffer
			begin := time.Now()
			if code := runContext(context.Background(), tt.args, &stderr); code != 1 {
				t.Fatalf("exit code %d, want 1; stderr:\n%s\nlog:\n%s", code, stderr.String(), logs.String())
			}
			if d := time.Since(begin); d < 150*time.Millisecond {
				t.Errorf("failed after %v, want about 200ms", d)
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr holds more than the log:\n%s", stderr.String())
			}
			if n := len(logStamp.FindAllString(logs.String(), -1)); n != 4 {
				t.Errorf("%d timestamped lines, want 4:\n%s", n, logs.String())
			}
			if got := logStamp.ReplaceAllString(logs.String(), ""); got != crashLog {
				t.Errorf("logged:\n%s\nwant:\n%s", got, crashLog)
			}
		})
	}
}

func TestCrasherAcceptsTheLongestSetting(t *testing.T) {
	name := strings.Repeat("A", 63)
	logs := captureLog(t)
	var stderr bytes.Buffer
	if code := runContext(context.Background(), []string{"crasher", "--fail", name}, &stderr); code != 1 {
		t.Fatalf("exit code %d, want 1; stderr:\n%s", code, stderr.String())
	}
	if !strings.Contains(logs.String(), " ERROR configuration is incomplete missing="+name+"\n") {
		t.Errorf("the log does not name the setting:\n%s", logs.String())
	}
}

// TestCrasherRefusesABadSettingFromTheEnvironment: what is not a setting's
// name is a usage error, and is neither printed nor logged.
func TestCrasherRefusesABadSettingFromTheEnvironment(t *testing.T) {
	t.Setenv("DEMO_FAIL", "postgres://app:hunter2@db/app")
	logs := captureLog(t)
	var stderr bytes.Buffer
	if code := runContext(context.Background(), []string{"crasher"}, &stderr); code != 2 {
		t.Fatalf("exit code %d, want 2; stderr:\n%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--fail (or $DEMO_FAIL) must be the name of a setting") {
		t.Errorf("stderr does not say what --fail takes:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "hunter2") || logs.String() != "" {
		t.Errorf("the value was printed, or something was logged; stderr:\n%s\nlog:\n%s", stderr.String(), logs.String())
	}
}

// TestCrasherRunsUntilSIGTERM: with nothing to fail on, the crasher logs one
// line, keeps running and ends with exit code 0 when the process is told to
// stop.
func TestCrasherRunsUntilSIGTERM(t *testing.T) {
	t.Setenv("DEMO_FAIL", "")
	t.Setenv("DEMO_BACKEND", "")
	logs := captureLog(t)
	var stderr bytes.Buffer
	code := make(chan int, 1)
	go func() { code <- run([]string{"crasher"}, &stderr) }()

	// The line is logged once the signal handler is in place.
	deadline := time.Now().Add(15 * time.Second)
	for !strings.HasSuffix(logs.String(), "\n") {
		select {
		case c := <-code:
			t.Fatalf("the role ended with exit code %d; stderr:\n%s", c, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the role did not log that it started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case c := <-code:
		t.Fatalf("the role ended by itself with exit code %d; stderr:\n%s", c, stderr.String())
	case <-time.After(500 * time.Millisecond): // longer than a failing start-up takes
	}

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-code:
		if c != 0 || stderr.Len() != 0 {
			t.Errorf("exit code %d, want 0 and an empty stderr; stderr:\n%s", c, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the role did not stop after SIGTERM")
	}
	if got := logStamp.ReplaceAllString(logs.String(), ""); got != "INFO started\n" {
		t.Errorf("logged:\n%s\nwant one info line saying that it started", logs.String())
	}
}

// TestManifestRunsTheCrasher: the demo manifest runs the crasher as one pod
// that a rollout replaces instead of joining, with nothing to fail on, and
// otherwise as it runs demo-worker.
func TestManifestRunsTheCrasher(t *testing.T) {
	data, err := os.ReadFile("../../examples/demo/manifests/demo.yaml")
	if err != nil {
		t.Fatal(err)
	}
	deployments := map[string]appsv1.Deployment{}
	for _, doc := range strings.Split(string(data), "\n---\n") {
		var kind struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &kind); err != nil {
			t.Fatalf("%v in:\n%s", err, doc)
		}
		if kind.Kind != "Deployment" {
			continue
		}
		var d appsv1.Deployment
		if err := yaml.UnmarshalStrict([]byte(doc), &d); err != nil {
			t.Fatalf("%v in:\n%s", err, doc)
		}
		deployments[d.Name] = d
	}
	crasher, ok := deployments["demo-crasher"]
	if !ok {
		t.Fatal("the manifest has no Deployment demo-crasher")
	}
	worker, ok := deployments["demo-worker"]
	if !ok {
		t.Fatal("the manifest has no Deployment demo-worker to compare with")
	}

	labels := map[string]string{"app": "demo-crasher"}
	spec := crasher.Spec
	if crasher.Namespace != "staging-demo" || !equality.Semantic.DeepEqual(crasher.Labels, labels) ||
		spec.Selector == nil || !equality.Semantic.DeepEqual(spec.Selector.MatchLabels, labels) ||
		!equality.Semantic.DeepEqual(spec.Template.Labels, labels) {
		t.Errorf("namespace %q, labels %v, selector %v, pod labels %v; want staging-demo and app=demo-crasher throughout",
			crasher.Namespace, crasher.Labels, spec.Selector, spec.Template.Labels)
	}
	if spec.Replicas == nil || *spec.Replicas != 1 {
		t.Errorf("replicas = %v, want 1", spec.Replicas)
	}
	if spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("strategy %q, want Recreate: the healthy pod must not stay beside a failing one", spec.Strategy.Type)
	}

	pod, like := spec.Template.Spec, worker.Spec.Template.Spec
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 {
		t.Fatalf("%d containers and %d init containers, want one container", len(pod.Containers), len(pod.InitContainers))
	}
	c, w := pod.Containers[0], like.Containers[0]
	if len(c.Command) != 0 || !slices.Equal(c.Args, []string{"crasher"}) {
		t.Errorf("command %q, args %q; want the image's entrypoint with the one argument crasher", c.Command, c.Args)
	}
	if len(c.Env) != 0 || len(c.EnvFrom) != 0 {
		t.Errorf("the container has environment variables; it must run healthy until a rollout sets DEMO_FAIL: %v %v", c.Env, c.EnvFrom)
	}
	if c.Image != w.Image || c.ImagePullPolicy != w.ImagePullPolicy {
		t.Errorf("image %q (%s), want demo-worker's %q (%s)", c.Image, c.ImagePullPolicy, w.Image, w.ImagePullPolicy)
	}
	if !equality.Semantic.DeepEqual(pod.AutomountServiceAccountToken, like.AutomountServiceAccountToken) ||
		!equality.Semantic.DeepEqual(pod.SecurityContext, like.SecurityContext) ||
		!equality.Semantic.DeepEqual(c.SecurityContext, w.SecurityContext) {
		t.Error("the service account token mount or a security context differs from demo-worker's")
	}
	if !equality.Semantic.DeepEqual(c.Resources, w.Resources) {
		t.Errorf("resources %+v, want demo-worker's %+v", c.Resources, w.Resources)
	}

	// As the manifest runs it, the role needs nothing else and does not fail.
	t.Setenv("DEMO_FAIL", "")
	t.Setenv("DEMO_BACKEND", "")
	captureLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stderr bytes.Buffer
	if code := runContext(ctx, c.Args, &stderr); code != 0 {
		t.Errorf("demo %s: exit code %d, want 0; stderr:\n%s", strings.Join(c.Args, " "), code, stderr.String())
	}
}
