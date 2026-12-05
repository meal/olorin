package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/slack"
)

func TestRunUsageErrors(t *testing.T) {
	t.Setenv("DEMO_BACKEND", "")
	t.Setenv("HOSTNAME", "")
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
		{"replay without recordings", []string{"advisor-replay"}, "--recordings is required"},
		{"flag of replay on backend", []string{"backend", "--recordings", "r"}, "flag provided but not defined: -recordings"},
		{"flag of capture on replay", []string{"advisor-replay", "--model", "m"}, "flag provided but not defined: -model"},
		{"flag of capture on backend", []string{"backend", "--model", "m"}, "flag provided but not defined: -model"},
		{"slack fake without token", []string{"slack-fake", "--channel", "C0123456789"}, "--token and --channel are required"},
		{"slack fake without channel", []string{"slack-fake", "--token", "t"}, "--token and --channel are required"},
		{"flag of replay on slack fake", []string{"slack-fake", "--recordings", "r"}, "flag provided but not defined: -recordings"},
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

// TestAdvisorCapture runs the capture role against a local server that
// answers with constructed, schema-valid content: no reads, and one
// hypothesis citing the first record the request offers.
func TestAdvisorCapture(t *testing.T) {
	firstID := regexp.MustCompile(`"enum":\["(E[0-9]+)"`)
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		auth.Store(r.Header.Get("Authorization"))
		content := `{"reads":[]}`
		if m := firstID.FindSubmatch(body); m != nil {
			content = `{"hypotheses":[{"text":"Workers wait.","evidence":["` + string(m[1]) + `"]}]}`
		}
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
			"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}}})
		_, _ = w.Write(b)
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
	want := []string{"a-scale.hypotheses.json", "a-scale.reads.json", "b-pool.hypotheses.json", "b-pool.reads.json",
		"c-prometheus-down.hypotheses.json", "c-prometheus-down.reads.json", "no-procedure.reads.json"}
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
	m := regexp.MustCompile(`listening on (\S+) with 8 recordings`).FindStringSubmatch(stderr.String())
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
