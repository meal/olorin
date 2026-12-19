package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/meal/olorin/internal/evidence"
)

// prometheus is a fake of query_range: one handler decides, from the query
// text, what the result holds. It records the queries and the Authorization
// headers it was sent.
type prometheus struct {
	*httptest.Server
	release chan struct{} // closed at cleanup: lets a hanging query go
	mu      sync.Mutex
	queries []string
	auth    []string
}

// fakePrometheus answers every query with one series holding one point at the
// requested end, except a query containing a key of odd: "many" gives two
// unlabelled series, "none" an empty result, "bad" HTTP 400, "big" and
// "small" a large and a fractional value, "hang" no answer. A query grouped
// by client gives one series per client.
func fakePrometheus(t *testing.T, odd map[string]string) *prometheus {
	t.Helper()
	p := &prometheus{release: make(chan struct{})}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		query, end := r.FormValue("query"), r.FormValue("end")
		p.mu.Lock()
		p.queries = append(p.queries, query)
		p.auth = append(p.auth, r.Header.Get("Authorization"))
		p.mu.Unlock()
		series := func(metric string, value int) string {
			return fmt.Sprintf(`{"metric":%s,"values":[[%s,"%d"]]}`, metric, end, value)
		}
		result := series(`{}`, 7)
		if strings.Contains(query, "sum by (client)") {
			result = series(`{"client":"worker"}`, 5) + "," + series(`{"client":"api"}`, 3)
		}
		for key, kind := range odd {
			if !strings.Contains(query, key) {
				continue
			}
			switch kind {
			case "many":
				result = series(`{"pod":"a"}`, 1) + "," + series(`{"pod":"b"}`, 2)
			case "none":
				result = ""
			case "big":
				result = series(`{}`, 2147483648)
			case "small":
				result = fmt.Sprintf(`{"metric":{},"values":[[%s,"0.012345678"]]}`, end)
			case "hang":
				select {
				case <-r.Context().Done():
				case <-p.release:
				}
				return
			case "bad":
				http.Error(w, `{"status":"error","errorType":"bad_data","error":"parse error"}`, http.StatusBadRequest)
				return
			}
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, result)
	}))
	t.Cleanup(func() {
		close(p.release)
		p.Close()
	})
	return p
}

const validConfig = "../../internal/config/testdata/valid.yaml"

func TestValidateReadsEveryPrometheusQueryOfAPlaybook(t *testing.T) {
	p := fakePrometheus(t, nil)
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", p.URL)
	if code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s\nstdout:\n%s", code, stderr, stdout)
	}
	for _, want := range []string{
		"namespace staging-demo, service demo-worker, deployment demo-worker",
		"queue.oldest_message_age: available, 7 s",
		"worker.busy_ratio: available, 7 ratio",
		"worker.ready_replicas: not read, answered by Kubernetes",
		"database.pool_connections_by_client: available, 2 rows by client (worker 5, api 3)",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, stdout)
		}
	}
	// 7 Prometheus evidence queries and the table a failed condition reads.
	if len(p.queries) != 8 {
		t.Errorf("Prometheus was sent %d queries, want 8: %q", len(p.queries), p.queries)
	}
	for _, q := range p.queries {
		if strings.Contains(q, "{{") || !strings.Contains(q, `namespace="staging-demo"`) {
			t.Errorf("query was not expanded for the configured service: %s", q)
		}
	}
	for _, a := range p.auth {
		if a != "" {
			t.Errorf("a request carried Authorization %q without a token file", a)
		}
	}
}

func TestValidateFailsOnAQueryThatCannotBeEvidence(t *testing.T) {
	p := fakePrometheus(t, map[string]string{
		"demo_pool_connections_free": "many",
		"avg(demo_worker_busy":       "none",
		"demo_queue_enqueued_total":  "bad",
	})
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", p.URL)
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	for _, want := range []string{
		"database.connection_headroom: error multiple_series",
		"worker.busy_ratio: missing",
		"queue.enqueue_rate: error bad_query",
		"queue.oldest_message_age: available, 7 s",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, stdout)
		}
	}
	if want := "3 queries cannot"; !strings.Contains(stderr, want) {
		t.Errorf("stderr does not contain %q:\n%s", want, stderr)
	}
}

// A table that a failed condition would read may well be empty now: that is
// reported and does not fail the run.
func TestValidateAcceptsAnEmptyTableOutsideEvidence(t *testing.T) {
	p := fakePrometheus(t, map[string]string{"sum by (client)": "none"})
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", p.URL)
	if code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s", code, stderr)
	}
	if want := "database.pool_connections_by_client: missing"; !strings.Contains(stdout, want) {
		t.Errorf("stdout does not contain %q:\n%s", want, stdout)
	}
}

func TestValidateStopsWhenPrometheusIsUnreachable(t *testing.T) {
	p := fakePrometheus(t, nil)
	url := p.URL
	p.Close()
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", url)
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr, "unreachable") || !strings.Contains(stderr, url) {
		t.Errorf("stderr does not name the address as unreachable:\n%s", stderr)
	}
	if stdout != "" {
		t.Errorf("a run that read nothing printed a report:\n%s", stdout)
	}
}

func TestValidateSendsTheToken(t *testing.T) {
	p := fakePrometheus(t, nil)
	token := filepath.Join(t.TempDir(), "token")
	write(t, token, "s3cret\n")
	code, _, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", p.URL, "--prometheus-token-file", token)
	if code != 0 {
		t.Fatalf("exit code %d, stderr:\n%s", code, stderr)
	}
	for _, a := range p.auth {
		if a != "Bearer s3cret" {
			t.Errorf("Authorization = %q, want the token", a)
		}
	}
}

// A playbook whose service no source configures has no namespace to ask
// about: nothing is read for it, and the report says so.
func TestValidateReadsNothingForAnUnconfiguredService(t *testing.T) {
	dir := knowledgeCopy(t, func(dir string) {
		path := filepath.Join(dir, "playbooks", "test.worker-capacity.yaml")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, strings.Replace(string(b), "service: demo-worker", "service: billing", 1))
	})
	p := fakePrometheus(t, nil)
	code, stdout, stderr := runValidate(t, "--knowledge", dir, "--config", validConfig, "--prometheus", p.URL)
	if code != 1 {
		t.Errorf("exit code %d, want 1: no query was read", code)
	}
	if want := "no query read"; !strings.Contains(stdout+stderr, want) {
		t.Errorf("output does not contain %q:\n%s%s", want, stdout, stderr)
	}
	if len(p.queries) != 0 {
		t.Errorf("Prometheus was sent %q", p.queries)
	}
}

func TestValidateLiveUsage(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"without a configuration", []string{"--knowledge", knowledgeDir, "--prometheus", "http://127.0.0.1:9090"}, "--prometheus needs --config"},
		{"an address that is not a URL", []string{"--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", "localhost:9090"}, "--prometheus"},
		{"a token file without an address", []string{"--knowledge", knowledgeDir, "--config", validConfig, "--prometheus-token-file", "/nonexistent"}, "--prometheus-token-file needs --prometheus"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runValidate(t, tt.args...)
			if code != 1 {
				t.Errorf("exit code %d, want 1", code)
			}
			if !strings.Contains(stderr, tt.want) {
				t.Errorf("stderr does not contain %q:\n%s", tt.want, stderr)
			}
			if stdout != "" {
				t.Errorf("printed a report:\n%s", stdout)
			}
		})
	}
}

// A report prints plain decimals, as a brief does: no exponent for a large
// value, and a long fraction cut to six significant digits.
func TestValidatePrintsValuesAsPlainDecimals(t *testing.T) {
	p := fakePrometheus(t, map[string]string{
		"demo_queue_dequeued_total": "big",
		"avg(demo_worker_busy":      "small",
	})
	_, stdout, _ := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", p.URL)
	for _, want := range []string{
		"queue.dequeue_rate: available, 2147480000 msg/s",
		"worker.busy_ratio: available, 0.0123457 ratio",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, stdout)
		}
	}
}

// One query that gets no answer must not cost the results already read: the
// report keeps them, names the query and sends no further one.
func TestValidateKeepsWhatWasReadWhenAQueryTimesOut(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the reader's 5 s query timeout")
	}
	p := fakePrometheus(t, map[string]string{"demo_queue_dequeued_total": "hang"})
	code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", p.URL)
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	for _, want := range []string{
		"queue.oldest_message_age: available, 7 s",
		"queue.enqueue_rate: available, 7 msg/s",
		"queue.dequeue_rate: error timeout",
		"worker.busy_ratio: not attempted, Prometheus did not answer query queue.dequeue_rate",
		"worker.ready_replicas: not read, answered by Kubernetes",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not contain %q:\n%s", want, stdout)
		}
	}
	// Three reads before the one that hung, and that one.
	if len(p.queries) != 4 {
		t.Errorf("Prometheus was sent %d queries, want 4: %q", len(p.queries), p.queries)
	}
	if !strings.Contains(stderr, "cannot be read as evidence") {
		t.Errorf("stderr:\n%s", stderr)
	}
}

// The reader classes an unusable token file as an unreachable Prometheus;
// the command must name the file instead, and send nothing.
func TestValidateNamesAnUnusableTokenFile(t *testing.T) {
	p := fakePrometheus(t, nil)
	empty := filepath.Join(t.TempDir(), "token")
	write(t, empty, "\n")
	for _, file := range []string{empty, filepath.Join(t.TempDir(), "absent")} {
		code, stdout, stderr := runValidate(t, "--knowledge", knowledgeDir, "--config", validConfig, "--prometheus", p.URL, "--prometheus-token-file", file)
		if code != 1 || !strings.Contains(stderr, "--prometheus-token-file") || !strings.Contains(stderr, file) || stdout != "" {
			t.Errorf("token file %s: exit code %d, stdout %q, stderr:\n%s", file, code, stdout, stderr)
		}
	}
	if len(p.queries) != 0 {
		t.Errorf("Prometheus was sent %q", p.queries)
	}
}

// A table read of the Kubernetes source has no `by`: the line then names no
// label instead of ending in "by ".
func TestLiveLineOfATableWithoutBy(t *testing.T) {
	ev := evidence.Evidence{State: evidence.StateAvailable, Rows: []evidence.Row{{Label: "CrashLoopBackOff", Value: 2}, {Label: "ErrImagePull", Value: 1}}}
	byReason := evidence.Query{ID: "triage.pods_waiting", Shape: evidence.ShapeTable, Unit: "pods"}
	line, usable := liveLine(byReason, ev, true)
	if want := "available, 2 rows (CrashLoopBackOff 2, ErrImagePull 1)"; line != want || !usable {
		t.Errorf("line = %q (usable %v), want %q", line, usable, want)
	}
	byPod := evidence.Query{ID: "worker.busy_by_pod", Shape: evidence.ShapeTable, By: "pod", Unit: "ratio"}
	ev.Truncated = true
	line, _ = liveLine(byPod, ev, true)
	if want := "available, 2 rows by pod (CrashLoopBackOff 2, ErrImagePull 1, more not shown)"; line != want {
		t.Errorf("line = %q, want %q", line, want)
	}
}
