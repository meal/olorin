package logs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/meal/olorin/internal/evidence"
)

// logServer is an API server that knows only the log subresource of pods.
// handle answers a request for the current or the previous log.
type logServer struct {
	handle func(w http.ResponseWriter, previous bool)

	mu       sync.Mutex
	requests []string // method, path and query of every request
}

func (s *logServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path+"?"+r.URL.Query().Encode())
	s.mu.Unlock()
	s.handle(w, r.URL.Query().Get("previous") == "true")
}

// refuseWith answers as the API server does when it refuses: a Status.
func refuseWith(w http.ResponseWriter, code int, reason metav1.StatusReason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Code: int32(code), Reason: reason, Message: message,
	})
}

// startLogServer serves handle and returns a ClientTailer that talks to it.
func startLogServer(t *testing.T, handle func(w http.ResponseWriter, previous bool)) (*logServer, ClientTailer) {
	t.Helper()
	s := &logServer{handle: handle}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return s, ClientTailer{Client: c}
}

func TestClientTailerRequest(t *testing.T) {
	cases := []struct {
		name              string
		previous          bool
		lines, limitBytes int64
		want              string
	}{
		{"the current log", false, 200, MaxBytes + 1, "GET /api/v1/namespaces/shop/pods/web-a/log?container=app&limitBytes=262145&tailLines=200"},
		{"the previous log", true, 50, 1024, "GET /api/v1/namespaces/shop/pods/web-a/log?container=app&limitBytes=1024&previous=true&tailLines=50"},
		{"without bounds", false, 0, 0, "GET /api/v1/namespaces/shop/pods/web-a/log?container=app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, tailer := startLogServer(t, func(w http.ResponseWriter, _ bool) { _, _ = io.WriteString(w, "one\ntwo\n") })
			rc, err := tailer.Tail(context.Background(), "shop", "web-a", "app", tc.previous, tc.lines, tc.limitBytes)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(rc)
			if err != nil || string(body) != "one\ntwo\n" {
				t.Errorf("read %q, %v", body, err)
			}
			if err := rc.Close(); err != nil {
				t.Error(err)
			}
			if want := []string{tc.want}; !reflect.DeepEqual(s.requests, want) {
				t.Errorf("requested %q\nwant      %q", s.requests, want)
			}
		})
	}
}

// A refusal comes back as the kind of error Excerpts tells apart.
func TestClientTailerRefusals(t *testing.T) {
	cases := []struct {
		name   string
		code   int
		reason metav1.StatusReason
		is     func(error) bool
	}{
		{"no such log", http.StatusBadRequest, metav1.StatusReasonBadRequest, apierrors.IsBadRequest},
		{"no such pod", http.StatusNotFound, metav1.StatusReasonNotFound, apierrors.IsNotFound},
		{"forbidden", http.StatusForbidden, metav1.StatusReasonForbidden, apierrors.IsForbidden},
		{"unauthorized", http.StatusUnauthorized, metav1.StatusReasonUnauthorized, apierrors.IsUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, tailer := startLogServer(t, func(w http.ResponseWriter, _ bool) { refuseWith(w, tc.code, tc.reason, "no") })
			rc, err := tailer.Tail(context.Background(), "shop", "web-a", "app", false, 200, MaxBytes+1)
			if rc != nil || !tc.is(err) {
				t.Errorf("got %v, %v", rc, err)
			}
		})
	}
}

// Source and ClientTailer together, against an API server's answers.
func TestExcerptsThroughTheClient(t *testing.T) {
	const previousGone = `previous terminated container "app" in pod "web-a" not found`
	excerpt := func(change func(*Excerpt)) []Excerpt {
		e := Excerpt{ID: "L1", Pod: "web-a", Container: "app"}
		change(&e)
		return []Excerpt{e}
	}
	cases := []struct {
		name         string
		handle       func(w http.ResponseWriter, previous bool)
		want         []Excerpt
		wantRequests int
	}{
		{
			name: "the previous log",
			handle: func(w http.ResponseWriter, previous bool) {
				if previous {
					_, _ = io.WriteString(w, "2026/12/17 10:00:00 panic: boom\n")
					return
				}
				_, _ = io.WriteString(w, "2026/12/17 10:00:05 starting\n")
			},
			want: excerpt(func(e *Excerpt) {
				e.Previous, e.State, e.Lines, e.Patterns = true, evidence.StateAvailable, 1, []Pattern{{1, "panic: boom"}}
			}),
			wantRequests: 1,
		},
		{
			name: "no previous log: the current one",
			handle: func(w http.ResponseWriter, previous bool) {
				if previous {
					refuseWith(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, previousGone)
					return
				}
				_, _ = io.WriteString(w, "2026/12/17 10:00:05 starting\n")
			},
			want: excerpt(func(e *Excerpt) {
				e.State, e.Lines, e.Patterns = evidence.StateAvailable, 1, []Pattern{{1, "starting"}}
			}),
			wantRequests: 2,
		},
		{
			name: "no log at all",
			handle: func(w http.ResponseWriter, _ bool) {
				refuseWith(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, `container "app" in pod "web-a" is waiting to start`)
			},
			want:         excerpt(func(e *Excerpt) { e.State = evidence.StateMissing }),
			wantRequests: 2,
		},
		{
			name: "forbidden",
			handle: func(w http.ResponseWriter, _ bool) {
				refuseWith(w, http.StatusForbidden, metav1.StatusReasonForbidden, "no")
			},
			want: excerpt(func(e *Excerpt) {
				e.Previous, e.State, e.ErrorClass = true, evidence.StateError, evidence.ClassForbidden
			}),
			wantRequests: 1,
		},
		{
			name: "the kubelet does not answer",
			handle: func(w http.ResponseWriter, _ bool) {
				refuseWith(w, http.StatusInternalServerError, metav1.StatusReasonInternalError, "dial tcp: connection refused")
			},
			want: excerpt(func(e *Excerpt) {
				e.Previous, e.State, e.ErrorClass = true, evidence.StateError, evidence.ClassUnreachable
			}),
			wantRequests: 1,
		},
		{
			name: "a refusal that is not a Status",
			handle: func(w http.ResponseWriter, _ bool) {
				http.Error(w, "<html>teapot</html>", http.StatusTeapot)
			},
			want: excerpt(func(e *Excerpt) {
				e.Previous, e.State, e.ErrorClass = true, evidence.StateError, evidence.ClassBadResponse
			}),
			wantRequests: 1,
		},
		{
			name: "a log that never comes",
			handle: func(w http.ResponseWriter, _ bool) {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				time.Sleep(300 * time.Millisecond) // longer than the test's timeout
			},
			want: excerpt(func(e *Excerpt) {
				e.Previous, e.State, e.ErrorClass = true, evidence.StateError, evidence.ClassTimeout
			}),
			wantRequests: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, tailer := startLogServer(t, tc.handle)
			src := &Source{Pods: reader(deployment("web"), pod("web-a", "app=1")), Logs: tailer, timeout: 100 * time.Millisecond}
			got := strip(src.Excerpts(context.Background(), target))
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
			if len(s.requests) != tc.wantRequests {
				t.Errorf("requests %q, want %d", s.requests, tc.wantRequests)
			}
		})
	}
}

// An unreachable API server is not a timeout.
func TestExcerptsUnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // nothing listens at its address any more
	c, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	src := &Source{Pods: reader(deployment("web"), pod("web-a", "app=0")), Logs: ClientTailer{Client: c}}
	got := strip(src.Excerpts(context.Background(), target))
	want := []Excerpt{{ID: "L1", Pod: "web-a", Container: "app", State: evidence.StateError, ErrorClass: evidence.ClassUnreachable}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}
