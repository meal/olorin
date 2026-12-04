package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"strings"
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
