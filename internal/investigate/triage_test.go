package investigate

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus/testutil"
	apiequality "k8s.io/apimachinery/pkg/api/equality"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/collect/logs"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/triage"
)

// troubledWorkload are triage values of a workload in a crash loop after a rollout:
// three replicas wanted, one ready. The autoscaler reads are left out, so
// they are missing.
var troubledWorkload = map[string]float64{
	"triage.replicas_desired":   3,
	"triage.replicas_ready":     1,
	"triage.pods_restarts":      7,
	"triage.pods_unschedulable": 0,
	"triage.rollout_age":        120,
	"triage.rollout_revisions":  1,
}

var troubledWorkloadRows = map[string][]evidence.Row{
	"triage.pods_waiting":    {{Label: "CrashLoopBackOff", Value: 2}},
	"triage.pods_terminated": {{Label: "OOMKilled", Value: 1}, {Label: "Error", Value: 1}},
	"triage.events":          {{Label: "BackOff", Value: 12}, {Label: "Killing", Value: 2}},
}

// calmWorkload are triage values of a workload with nothing to find.
var calmWorkload = map[string]float64{
	"triage.replicas_desired":   2,
	"triage.replicas_ready":     2,
	"triage.pods_restarts":      0,
	"triage.pods_unschedulable": 0,
	"triage.rollout_revisions":  0,
}

// withTriage switches triage on and makes the Kubernetes stub answer the
// playbook's read and the built-in reads from values and rows.
func (h *harness) withTriage(values map[string]float64, rows map[string][]evidence.Row) {
	h.cfg.Triage = &config.Triage{}
	all := maps.Clone(healthy)
	maps.Copy(all, values)
	h.kube = &stub{name: evidence.SourceKubernetes, values: all, rows: rows}
}

// store makes the incident-store source a stub with these counts.
func (h *harness) store(earlier, elsewhere float64) *stub {
	s := &stub{name: evidence.SourceOlorin, values: map[string]float64{
		"triage.earlier_episodes": earlier, "triage.firing_elsewhere": elsewhere,
	}}
	h.incidents = func(*v1alpha1.Incident) evidence.LiveSource { return s }
	return s
}

func findingKinds(tr *v1alpha1.Triage) []string {
	var out []string
	for _, f := range tr.Findings {
		out = append(out, string(f.Kind)+" "+strings.Join(f.Evidence, ","))
	}
	return out
}

func storedTriageRecord(t *testing.T, inv *v1alpha1.Investigation, id string) v1alpha1.EvidenceRecord {
	t.Helper()
	for _, r := range inv.Triage.Records {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("no triage record %s", id)
	return v1alpha1.EvidenceRecord{}
}

// TestTriageStored: with triage on, every investigation with a known target
// stores the built-in reads as T1… in the fixed order and the findings that
// follow from them, and its outcome, evidence and decision are exactly those
// of the same investigation without triage.
func TestTriageStored(t *testing.T) {
	cases := []struct {
		name    string
		outcome v1alpha1.InvestigationOutcome
		setup   func(*harness)
		mutate  func(*v1alpha1.Incident)
	}{
		{name: "complete", outcome: v1alpha1.OutcomeComplete},
		{name: "partial", outcome: v1alpha1.OutcomePartial, setup: func(h *harness) {
			h.prom.classes = map[string]string{"queue.enqueue_rate": evidence.ClassBadResponse}
		}},
		{name: "noprocedure", outcome: v1alpha1.OutcomeNoProcedure, mutate: func(inc *v1alpha1.Incident) {
			inc.Spec.AlertName = "DiskFull"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if tc.setup != nil {
				tc.setup(h)
			}
			mutate := func(inc *v1alpha1.Incident) {
				if tc.mutate != nil {
					tc.mutate(inc)
				}
			}
			h.start()
			h.create("inc-plain-"+tc.name, mutate)
			plain := h.await("inc-plain-" + tc.name).Status.Investigation
			h.stopped()

			h.withTriage(troubledWorkload, troubledWorkloadRows)
			h.store(2, 0)
			h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
				return []kube.Event{{Time: h.clock.Now(), Type: "Warning", Object: "Pod/demo-worker-1", Reason: "BackOff", Message: "restarting"}}, nil
			}
			h.start()
			h.create("inc-triage-"+tc.name, mutate)
			inv := h.await("inc-triage-" + tc.name).Status.Investigation

			if plain.Outcome != tc.outcome || inv.Outcome != tc.outcome {
				t.Errorf("outcome: %s without triage, %s with; want %s", plain.Outcome, inv.Outcome, tc.outcome)
			}
			if !apiequality.Semantic.DeepEqual(plain.Evidence, inv.Evidence) {
				t.Errorf("evidence changed with triage:\n%+v\n%+v", plain.Evidence, inv.Evidence)
			}
			if !apiequality.Semantic.DeepEqual(plain.Decision, inv.Decision) || !apiequality.Semantic.DeepEqual(plain.Playbook, inv.Playbook) {
				t.Errorf("decision or playbook changed with triage: %+v / %+v", plain.Decision, inv.Decision)
			}
			if plain.Triage != nil {
				t.Errorf("triage stored while disabled: %+v", plain.Triage)
			}
			if inv.Triage == nil {
				t.Fatal("no triage stored")
			}

			queries := triage.Queries()
			if len(inv.Triage.Records) != len(queries) {
				t.Fatalf("%d triage records, want %d", len(inv.Triage.Records), len(queries))
			}
			for i, q := range queries {
				r := inv.Triage.Records[i]
				if r.ID != triage.ID(i) || r.QueryID != q.ID || r.Source != q.Source || r.Unit != q.Unit {
					t.Errorf("record %d = %+v, want %s of %s (%s, %s)", i, r, triage.ID(i), q.ID, q.Source, q.Unit)
				}
			}
			if r := storedTriageRecord(t, inv, "T2"); r.State != "available" || r.Value != "1" || r.ObservedAt == nil {
				t.Errorf("T2 = %+v, want available 1 with its time", r)
			}
			if r := storedTriageRecord(t, inv, "T4"); r.State != "available" || r.Value != "" ||
				!slices.Equal(r.Rows, []v1alpha1.EvidenceRow{{Label: "CrashLoopBackOff", Value: "2"}}) {
				t.Errorf("T4 = %+v, want the table of waiting reasons", r)
			}
			if r := storedTriageRecord(t, inv, "T9"); r.State != "missing" || r.Value != "" {
				t.Errorf("T9 = %+v, want missing (no autoscaler)", r)
			}
			if r := storedTriageRecord(t, inv, "T12"); r.Source != evidence.SourceOlorin || r.State != "available" || r.Value != "2" {
				t.Errorf("T12 = %+v, want 2 from the incident store", r)
			}
			if r := storedTriageRecord(t, inv, "T13"); r.State != "available" || r.Value != "0" {
				t.Errorf("T13 = %+v, want an available zero", r)
			}
			want := []string{"CrashLoop T4,T3", "OOMKilled T5", "ReplicasNotReady T1,T2", "RolloutInWindow T8,T7", "Recurring T12"}
			if got := findingKinds(inv.Triage); !slices.Equal(got, want) {
				t.Errorf("findings = %q, want %q", got, want)
			}
			if inv.Triage.Logs != nil {
				t.Errorf("logs stored without triage.logs: %+v", inv.Triage.Logs)
			}
			// The timeline is read whenever the target is known.
			if inv.TimelineState != v1alpha1.TimelineComplete || len(inv.Timeline) != 1 {
				t.Errorf("timeline %+v, state %q; want the event, Complete", inv.Timeline, inv.TimelineState)
			}
			// A missing triage record is not the playbook's missing evidence.
			if inv.Decision != nil && slices.ContainsFunc(inv.Decision.Missing, func(id string) bool { return strings.HasPrefix(id, "triage.") }) {
				t.Errorf("decision lists triage reads as missing: %+v", inv.Decision.Missing)
			}
			if _, err := TriageOf(inv); err != nil {
				t.Errorf("the stored triage does not read back: %v", err)
			}
			for kind, want := range map[v1alpha1.FindingKind]float64{v1alpha1.FindingCrashLoop: 1, v1alpha1.FindingRecurring: 1, v1alpha1.FindingImagePull: 0} {
				if got := testutil.ToFloat64(h.metrics.findings.WithLabelValues(string(kind))); got != want {
					t.Errorf("findings{kind=%s} = %v, want %v", kind, got, want)
				}
			}
			// Triage records are not counted as the playbook's evidence.
			if got := testutil.ToFloat64(h.metrics.evidence.WithLabelValues(evidence.SourceOlorin, "available")); got != 0 {
				t.Errorf("evidence{source=olorin} = %v, want 0", got)
			}
		})
	}
}

// TestTriageDisabledStoresWhatItDid: without a triage block the stored
// record carries none of the new fields, no built-in read is made and a
// NoProcedure investigation still reads no timeline.
func TestTriageDisabledStoresWhatItDid(t *testing.T) {
	h := newHarness(t)
	store := h.store(3, 3)
	var logsRead, listed atomic.Int32
	h.logs = func(context.Context, evidence.Target) []logs.Excerpt {
		logsRead.Add(1)
		return []logs.Excerpt{{ID: "L1", State: evidence.StateMissing}}
	}
	h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
		listed.Add(1)
		return nil, nil
	}
	h.start()
	h.create("inc-off")
	h.create("inc-off-noproc", func(inc *v1alpha1.Incident) { inc.Spec.AlertName = "DiskFull" })
	inv := h.await("inc-off").Status.Investigation
	noproc := h.await("inc-off-noproc").Status.Investigation

	for name, inv := range map[string]*v1alpha1.Investigation{"complete": inv, "noprocedure": noproc} {
		raw, err := json.Marshal(inv)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"triage", "run", "request", "advice"} {
			if _, ok := fields[key]; ok {
				t.Errorf("%s: stored investigation has %q: %s", name, key, raw)
			}
		}
	}
	if noproc.TimelineState != "" || noproc.Timeline != nil {
		t.Errorf("NoProcedure without triage: timeline %+v, state %q; want none", noproc.Timeline, noproc.TimelineState)
	}
	if got := listed.Load(); got != 1 {
		t.Errorf("event list called %d times, want 1 (the playbook's investigation only)", got)
	}
	if got := h.kube.callCount(); got != 1 {
		t.Errorf("kubernetes calls = %d, want 1 (the playbook's read only)", got)
	}
	if got := store.callCount(); got != 0 || logsRead.Load() != 0 {
		t.Errorf("incident store read %d times, logs %d times; want neither", got, logsRead.Load())
	}
}

// TestTriageNotForNoTarget: an incident whose service is not configured has
// no workload to read.
func TestTriageNotForNoTarget(t *testing.T) {
	h := newHarness(t)
	h.withTriage(troubledWorkload, troubledWorkloadRows)
	store := h.store(1, 1)
	h.start()
	h.create("inc-triage-notarget", func(inc *v1alpha1.Incident) { inc.Spec.Service = "billing" })
	inv := h.await("inc-triage-notarget").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeNoTarget || inv.Triage != nil || inv.TimelineState != "" {
		t.Errorf("investigation = %+v, want NoTarget without triage or timeline", inv)
	}
	if k, s := h.kube.callCount(), store.callCount(); k != 0 || s != 0 {
		t.Errorf("calls: kubernetes %d, incident store %d; want none", k, s)
	}
}

// TestTriageForbidden: a Role that does not allow the pod list leaves those
// triage records in error/forbidden. The playbook's outcome is untouched, no
// finding follows from a record that was not read, and the other built-in
// reads are still made.
func TestTriageForbidden(t *testing.T) {
	h := newHarness(t)
	h.withTriage(troubledWorkload, troubledWorkloadRows)
	h.kube.detail = "pods is forbidden: User \"system:serviceaccount:olorin:olorin\" cannot list resource"
	h.kube.classes = map[string]string{}
	for _, id := range []string{"triage.pods_restarts", "triage.pods_waiting", "triage.pods_terminated", "triage.pods_unschedulable"} {
		h.kube.classes[id] = evidence.ClassForbidden
	}
	// No incident-store source: its reads are source_disabled.
	h.start()
	h.create("inc-forbidden")
	inv := h.await("inc-forbidden").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomeComplete || inv.Decision == nil || len(inv.Decision.Missing) != 0 {
		t.Errorf("outcome %s, decision %+v; want Complete with nothing missing", inv.Outcome, inv.Decision)
	}
	if inv.Triage == nil {
		t.Fatal("no triage stored")
	}
	for _, id := range []string{"T3", "T4", "T5", "T6"} {
		if r := storedTriageRecord(t, inv, id); r.State != "error" || r.ErrorClass != evidence.ClassForbidden || r.Value != "" || r.Rows != nil {
			t.Errorf("%s = %+v, want error/forbidden without a value", id, r)
		}
	}
	for _, id := range []string{"T12", "T13"} {
		if r := storedTriageRecord(t, inv, id); r.State != "error" || r.ErrorClass != evidence.ClassSourceDisabled {
			t.Errorf("%s = %+v, want error/source_disabled", id, r)
		}
	}
	if r := storedTriageRecord(t, inv, "T1"); r.State != "available" || r.Value != "3" {
		t.Errorf("T1 = %+v, want available 3", r)
	}
	want := []string{"ReplicasNotReady T1,T2", "RolloutInWindow T8,T7"}
	if got := findingKinds(inv.Triage); !slices.Equal(got, want) {
		t.Errorf("findings = %q, want %q", got, want)
	}
	raw, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "serviceaccount") {
		t.Errorf("the source's error text was stored: %s", raw)
	}
}

// TestTriageSharesTheSourceVerdict: a Kubernetes source that timed out for
// the playbook is not asked the built-in reads either, and the incident
// store, another source, still is.
func TestTriageSharesTheSourceVerdict(t *testing.T) {
	h := newHarness(t)
	h.withTriage(troubledWorkload, troubledWorkloadRows)
	h.kube.class = evidence.ClassUnreachable
	h.store(1, 0)
	h.start()
	h.create("inc-kube-down")
	inv := h.await("inc-kube-down").Status.Investigation

	if inv.Outcome != v1alpha1.OutcomePartial {
		t.Errorf("outcome = %s, want Partial", inv.Outcome)
	}
	if got := h.kube.callCount(); got != 1 {
		t.Errorf("kubernetes calls = %d, want 1: the source was down for the rest of the run", got)
	}
	if r := storedTriageRecord(t, inv, "T1"); r.State != "error" || r.ErrorClass != evidence.ClassNotAttempted {
		t.Errorf("T1 = %+v, want error/not_attempted", r)
	}
	if got := findingKinds(inv.Triage); !slices.Equal(got, []string{"Recurring T12"}) {
		t.Errorf("findings = %q, want only Recurring", got)
	}
}

// logReader counts its calls and answers with a fixed result.
type logReader struct {
	mu      sync.Mutex
	calls   int
	targets []evidence.Target
	out     []logs.Excerpt
}

func (l *logReader) read(_ context.Context, t evidence.Target) []logs.Excerpt {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	l.targets = append(l.targets, t)
	return l.out
}

func (l *logReader) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// TestLogsStored: with triage.logs the excerpts are read when the records
// show trouble and stored with IDs, states, classes, counts and patterns;
// the text of a failure stays out of status.
func TestLogsStored(t *testing.T) {
	h := newHarness(t)
	h.withTriage(troubledWorkload, troubledWorkloadRows)
	h.cfg.Triage.Logs = &config.TriageLogs{TailLines: 200}
	reader := &logReader{out: []logs.Excerpt{
		{
			ID: "L1", Pod: "demo-worker-7d9-abcde", Container: "worker", Previous: true, State: evidence.StateAvailable,
			Lines: 180, Truncated: true,
			Patterns: []logs.Pattern{{Count: 120, Sample: "panic: connection refused"}, {Count: 60, Sample: "retrying in #s"}},
		},
		{
			ID: "L2", Pod: "demo-worker-7d9-fghij", Container: "worker", State: evidence.StateError,
			ErrorClass: evidence.ClassForbidden, Detail: "pods \"demo-worker-7d9-fghij\" is forbidden: cannot get resource pods/log",
		},
	}}
	h.logs = reader.read
	h.start()
	h.create("inc-logs", func(inc *v1alpha1.Incident) { inc.Spec.AlertName = "DiskFull" })
	inv := h.await("inc-logs").Status.Investigation

	want := []v1alpha1.LogExcerpt{
		{
			ID: "L1", Pod: "demo-worker-7d9-abcde", Container: "worker", Previous: true, State: "available",
			Lines: 180, Truncated: true,
			Patterns: []v1alpha1.LogPattern{{Count: 120, Sample: "panic: connection refused"}, {Count: 60, Sample: "retrying in #s"}},
		},
		{ID: "L2", Pod: "demo-worker-7d9-fghij", Container: "worker", State: "error", ErrorClass: evidence.ClassForbidden},
	}
	if inv.Triage == nil || !apiequality.Semantic.DeepEqual(inv.Triage.Logs, want) {
		t.Fatalf("logs = %+v, want %+v", inv.Triage, want)
	}
	if reader.count() != 1 || reader.targets[0] != (evidence.Target{Namespace: "staging-demo", Service: "demo-worker", Deployment: "demo-worker"}) {
		t.Errorf("logs read %d times of %+v, want once of the configured target", reader.count(), reader.targets)
	}
	raw, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "cannot get resource") {
		t.Errorf("the log reader's error text was stored: %s", raw)
	}
	if got := LogsOf(inv); len(got) != 2 || got[0].Patterns[0].Count != 120 {
		t.Errorf("the stored logs do not read back: %+v", got)
	}
	for state, want := range map[string]float64{"available": 1, "error": 1, "missing": 0} {
		if got := testutil.ToFloat64(h.metrics.logExcerpts.WithLabelValues(state)); got != want {
			t.Errorf("log_excerpts{state=%s} = %v, want %v", state, got, want)
		}
	}
}

// TestLogsStoredWithoutAPod: when the pod list itself failed, the log reader
// returns one excerpt in error that names no pod and no container. It is
// stored like any other.
func TestLogsStoredWithoutAPod(t *testing.T) {
	h := newHarness(t)
	h.withTriage(troubledWorkload, troubledWorkloadRows)
	h.cfg.Triage.Logs = &config.TriageLogs{TailLines: 200}
	reader := &logReader{out: []logs.Excerpt{{
		ID: "L1", State: evidence.StateError, ErrorClass: evidence.ClassForbidden,
		Detail: "pods is forbidden: cannot list resource",
	}}}
	h.logs = reader.read
	h.start()
	h.create("inc-logs-nopod")
	inv := h.await("inc-logs-nopod").Status.Investigation

	want := []v1alpha1.LogExcerpt{{ID: "L1", State: "error", ErrorClass: evidence.ClassForbidden}}
	if inv.Triage == nil || !apiequality.Semantic.DeepEqual(inv.Triage.Logs, want) {
		t.Fatalf("logs = %+v, want %+v", inv.Triage, want)
	}
	if inv.Outcome != v1alpha1.OutcomeComplete {
		t.Errorf("outcome = %s, want Complete: a failed log read changes nothing else", inv.Outcome)
	}
	if got := testutil.ToFloat64(h.metrics.logExcerpts.WithLabelValues("error")); got != 1 {
		t.Errorf("log_excerpts{state=error} = %v, want 1", got)
	}
}

// TestLogsOnlyWhenWantedAndEnabled: logs are not read for a workload whose
// records show no trouble, without the triage.logs block, without a reader,
// or once the run's deadline has passed.
func TestLogsOnlyWhenWantedAndEnabled(t *testing.T) {
	excerpt := []logs.Excerpt{{ID: "L1", Pod: "p", Container: "c", State: evidence.StateMissing}}
	cases := []struct {
		name   string
		values map[string]float64
		logs   *config.TriageLogs
		setup  func(*harness)
		reads  int
	}{
		{name: "calm", values: calmWorkload, logs: &config.TriageLogs{TailLines: 200}},
		{name: "disabled", values: troubledWorkload},
		{name: "wanted", values: troubledWorkload, logs: &config.TriageLogs{TailLines: 200}, reads: 1},
		{name: "late", values: troubledWorkload, logs: &config.TriageLogs{TailLines: 200}, setup: func(h *harness) {
			// Thirteen built-in reads of 40 ms each outlast the run.
			h.kube.delay, h.deadline = 40*time.Millisecond, 300*time.Millisecond
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.withTriage(tc.values, nil)
			h.cfg.Triage.Logs = tc.logs
			if tc.setup != nil {
				tc.setup(h)
			}
			reader := &logReader{out: excerpt}
			h.logs = reader.read
			h.start()
			h.create("inc-logs-"+tc.name, func(inc *v1alpha1.Incident) { inc.Spec.AlertName = "DiskFull" })
			inv := h.await("inc-logs-" + tc.name).Status.Investigation

			if got := reader.count(); got != tc.reads {
				t.Errorf("logs read %d times, want %d", got, tc.reads)
			}
			if inv.Triage == nil || len(inv.Triage.Logs) != tc.reads {
				t.Errorf("triage = %+v, want %d log excerpts", inv.Triage, tc.reads)
			}
		})
	}

	t.Run("no reader", func(t *testing.T) {
		h := newHarness(t)
		h.withTriage(troubledWorkload, nil)
		h.cfg.Triage.Logs = &config.TriageLogs{TailLines: 200}
		h.start()
		h.create("inc-logs-noreader")
		if inv := h.await("inc-logs-noreader").Status.Investigation; inv.Triage == nil || inv.Triage.Logs != nil {
			t.Errorf("triage = %+v, want records and no logs", inv.Triage)
		}
	})
}

// TestStoredLogsFitTheCRD: whatever a log reader returns, what is stored
// passes the CRD's validation, because a rejected field would fail the whole
// status write on every retry.
func TestStoredLogsFitTheCRD(t *testing.T) {
	long := strings.Repeat("é", 300)
	var patterns []logs.Pattern
	for i := range 9 {
		patterns = append(patterns, logs.Pattern{Count: 9 - i, Sample: long})
	}
	in := []logs.Excerpt{
		{ID: "L7", Pod: strings.Repeat("p", 300), Container: strings.Repeat("c", 100), State: evidence.StateAvailable, Lines: -4,
			Patterns: append([]logs.Pattern{{Count: 0, Sample: "never seen"}, {Count: 3, Sample: "a\x00b\u202ec\nd"}}, patterns...)},
		{ID: "L7", State: "unknown"},
		{ID: "", State: evidence.StateError, ErrorClass: evidence.ClassTimeout, Detail: "context deadline exceeded", Lines: 5,
			Patterns: []logs.Pattern{{Count: 1, Sample: "x"}}},
		{ID: "L3", State: evidence.StateMissing, ErrorClass: "leftover"},
		{ID: "L4", State: evidence.StateAvailable},
	}
	got := storedLogs(in)

	if len(got) != v1alpha1.MaxLogExcerpts {
		t.Fatalf("%d excerpts stored, want %d", len(got), v1alpha1.MaxLogExcerpts)
	}
	first := got[0]
	if first.ID != "L1" || len(first.Pod) != 253 || len(first.Container) != 63 || first.Lines != 0 || first.State != "available" {
		t.Errorf("first excerpt = %+v, want L1 with cut names and no negative count", first)
	}
	if len(first.Patterns) != v1alpha1.MaxLogPatterns {
		t.Fatalf("%d patterns stored, want %d", len(first.Patterns), v1alpha1.MaxLogPatterns)
	}
	if first.Patterns[0].Sample != "a b c d" || first.Patterns[0].Count != 3 {
		t.Errorf("first pattern = %+v, want the cleaned sample (a pattern without lines is left out)", first.Patterns[0])
	}
	for _, p := range first.Patterns {
		if len(p.Sample) > v1alpha1.MaxLogSample || !utf8.ValidString(p.Sample) || p.Count < 1 {
			t.Errorf("pattern %+v breaks the stored limits", p)
		}
	}
	// The excerpt in an unknown state is dropped; the next one takes its number.
	second := got[1]
	if second.ID != "L2" || second.State != "error" || second.ErrorClass != evidence.ClassTimeout || second.Patterns != nil || second.Lines != 0 {
		t.Errorf("second excerpt = %+v, want L2 in error/timeout with nothing else", second)
	}
	if out := storedLogs(nil); out != nil {
		t.Errorf("no excerpts stored as %+v, want nil", out)
	}
	if out := storedLogs([]logs.Excerpt{{ID: "L1", State: evidence.StateMissing, ErrorClass: "leftover"}}); len(out) != 1 || out[0].ErrorClass != "" {
		t.Errorf("a missing excerpt = %+v, want no error class", out)
	}
}

// TestTimelineBeforeTriage: the event timeline is read before triage's own
// reads, as it was before triage existed. Slow reads that use the run's
// deadline up cost triage records, never the timeline.
func TestTimelineBeforeTriage(t *testing.T) {
	h := newHarness(t)
	h.withTriage(nil, nil)
	h.kube.delay = 40 * time.Millisecond
	h.deadline = 400 * time.Millisecond
	var listed atomic.Int32
	h.timeline = func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error) {
		listed.Add(1)
		return []kube.Event{{Time: clockStart.Add(-time.Minute), Type: "Warning", Object: "Pod/demo-worker-x", Reason: "BackOff", Message: "m"}}, nil
	}
	h.start()
	h.create("inc-timeline-first")
	inv := h.await("inc-timeline-first").Status.Investigation

	if got := listed.Load(); got != 1 {
		t.Errorf("event list called %d times, want 1", got)
	}
	if inv.TimelineState != v1alpha1.TimelineComplete || len(inv.Timeline) != 1 {
		t.Errorf("timeline %+v, state %q; want one event, Complete", inv.Timeline, inv.TimelineState)
	}
	unsent := 0
	if inv.Triage != nil {
		for _, r := range inv.Triage.Records {
			if r.ErrorClass == evidence.ClassNotAttempted {
				unsent++
			}
		}
	}
	if unsent == 0 {
		t.Error("test setup: every triage read was made, so the deadline was not used up")
	}
}
