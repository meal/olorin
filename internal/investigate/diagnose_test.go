package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
)

// logLines collects what a logger writes, one string per line.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) context() context.Context {
	logger := funcr.New(func(prefix, args string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, args)
	}, funcr.Options{})
	return ctrl.LoggerInto(context.Background(), logger)
}

// with returns the lines that contain every one of parts.
func (l *logLines) with(parts ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(line, p)
		}
		if all {
			out = append(out, line)
		}
	}
	return out
}

// firingIncident is an Incident of the test configuration as the receiver
// stores it, started ten minutes before clockStart.
func firingIncident() *v1alpha1.Incident {
	starts := metav1.NewTime(clockStart.Add(-10 * time.Minute))
	return &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: "olorin", Name: "inc-log"},
		Spec: v1alpha1.IncidentSpec{
			Source: sourceName, Cluster: "demo", Environment: "staging",
			AlertName: alertName, Service: "demo-worker", Fingerprint: "f00d",
			StartsAt: starts, State: v1alpha1.StateFiring, FirstReceivedAt: starts, LastReceivedAt: starts,
		},
	}
}

// TestFailedReadsAreLoggedNeverStored: the error text of a failed read and
// of a failed event list reaches the log, one line each, and neither the
// stored investigation nor the brief.
func TestFailedReadsAreLoggedNeverStored(t *testing.T) {
	const detail = "dial tcp: lookup prometheus.monitoring: no such host"
	const eventsDetail = `events is forbidden: User "system:serviceaccount:olorin:olorin" cannot list resource "events"`
	k := knowledge(t)
	prom := &stub{name: evidence.SourcePrometheus, values: healthy, detail: detail,
		classes: map[string]string{"queue.enqueue_rate": evidence.ClassBadQuery, "worker.busy_ratio": evidence.ClassBadResponse}}
	r := &Reconciler{
		Config: newHarnessConfig(), Knowledge: k,
		Sources: map[string]evidence.LiveSource{
			evidence.SourcePrometheus: prom,
			evidence.SourceKubernetes: &stub{name: evidence.SourceKubernetes, values: healthy},
		},
		Timeline: func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
			return nil, errors.New(eventsDetail)
		},
		Now: func() time.Time { return clockStart },
	}
	var log logLines
	inc := firingIncident()
	inv, _ := r.investigate(log.context(), inc)

	failed := log.with("evidence read failed")
	if len(failed) != 2 {
		t.Fatalf("failed-read lines = %q, want one per failed read (2)", failed)
	}
	for query, class := range map[string]string{"queue.enqueue_rate": "bad_query", "worker.busy_ratio": "bad_response"} {
		if got := log.with("evidence read failed", `"queryID"="`+query+`"`, `"source"="prometheus"`, `"class"="`+class+`"`, detail); len(got) != 1 {
			t.Errorf("no single line for %s with source, class and detail; lines: %q", query, log.lines)
		}
	}
	// The logger quotes the text, so match a part without quotes.
	if got := log.with("event list failed", "cannot list resource"); len(got) != 1 {
		t.Errorf("event list error not logged once; lines: %q", log.lines)
	}

	stored, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{detail, eventsDetail, "no such host", "forbidden"} {
		if strings.Contains(string(stored), text) {
			t.Errorf("stored investigation holds error text %q: %s", text, stored)
		}
	}
	inc.Status.Investigation = inv
	out := renderBrief(t, inc, k)
	for _, text := range []string{detail, eventsDetail, "no such host", "forbidden"} {
		if strings.Contains(out, text) {
			t.Errorf("brief shows error text %q:\n%s", text, out)
		}
	}
	mustContain(t, out, "queue.enqueue_rate: error (bad_query)")
}
