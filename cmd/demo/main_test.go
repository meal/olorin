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
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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
		{"flag of capture on backend", []string{"backend", "--model", "m"}, "flag provided but not defined: -model"},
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
