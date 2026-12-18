package investigate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/testenv"
	"github.com/meal/olorin/internal/triage"
)

// scripted is a constructed model server for the agent's steps. Nothing it
// answers was recorded from a real model: every plan request gets the next
// entry of plans, every conclude request gets conclude, and a step named in
// fail gets HTTP 503. It keeps what it was asked.
type scripted struct {
	plans    []string
	conclude string
	fail     map[string]bool
	// hold, when set, keeps every request until it is closed or the client
	// gives up.
	hold chan struct{}

	mu    sync.Mutex
	asked []scriptedRequest
	plan  int
}

// scriptedRequest is one request as the scripted model saw it.
type scriptedRequest struct {
	step, user, schema string
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		ResponseFormat struct {
			JSONSchema struct {
				Name   string          `json:"name"`
				Schema json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err := json.Unmarshal(b, &req); err != nil || len(req.Messages) != 2 {
		http.Error(w, "not a chat-completion request of two messages", http.StatusBadRequest)
		return
	}
	step := req.ResponseFormat.JSONSchema.Name
	s.mu.Lock()
	s.asked = append(s.asked, scriptedRequest{step: step, user: req.Messages[1].Content, schema: string(req.ResponseFormat.JSONSchema.Schema)})
	content := s.conclude
	if step == advisor.StepPlan {
		content = ""
		if s.plan < len(s.plans) {
			content = s.plans[s.plan]
		}
		s.plan++
	}
	s.mu.Unlock()
	if s.hold != nil {
		select {
		case <-s.hold:
		case <-r.Context().Done():
			return
		}
	}
	if s.fail[step] || content == "" {
		http.Error(w, "scripted failure", http.StatusServiceUnavailable)
		return
	}
	out, err := json.Marshal(map[string]any{
		"id": "scripted", "object": "chat.completion",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 7, "completion_tokens": 3},
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

func (s *scripted) requests() []scriptedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

func (s *scripted) steps() []string {
	var steps []string
	for _, r := range s.requests() {
		steps = append(steps, r.step)
	}
	return steps
}

// agentValues answer every query of the test catalogue.
func agentValues() map[string]float64 {
	v := maps.Clone(healthy)
	v["database.pool_connections_by_client"] = 19
	v["database.pool_connections_in_use"] = 17
	v["worker.busy_workers"] = 2
	return v
}

// newAgentAdvice is a direct advice controller in agent mode whose model is
// the scripted server and whose sources are stubs answering values.
func newAgentAdvice(t *testing.T, agent config.Agent, model *scripted, values map[string]float64) *directAdvice {
	t.Helper()
	d := newDirectAdvice(t, "range-healthy.json")
	d.model = newModel(t, model)
	d.r.Advisor = &advisor.Client{URL: d.model.URL, Model: "scripted"}
	d.r.Config.Advisor = &config.Advisor{Agent: &agent}
	d.r.Sources = map[string]evidence.LiveSource{
		evidence.SourcePrometheus: &stub{name: evidence.SourcePrometheus, values: values},
		evidence.SourceKubernetes: &stub{name: evidence.SourceKubernetes, values: values},
	}
	return d
}

// The stored log sample of the fixtures; nothing else holds this text.
const logSample = "panic: cannot reach the ledger"

// storedTriage is what a triage run stores for a crash-looping workload: the
// thirteen records in order (desired, ready and restarts measured, the
// waiting table with a crash loop, no earlier episodes, the rest without
// data), the two findings that follow, and two log excerpts, one available
// and one that could not be read.
func storedTriage() *v1alpha1.Triage {
	observed := metav1.NewTime(captureEnd.Add(-30 * time.Second))
	tri := &v1alpha1.Triage{}
	for i, q := range triage.Queries() {
		rec := v1alpha1.EvidenceRecord{ID: triage.ID(i), QueryID: q.ID, Source: q.Source, Unit: q.Unit, State: string(evidence.StateMissing)}
		value := func(v string) {
			rec.State, rec.Value, rec.ObservedAt = string(evidence.StateAvailable), v, &observed
		}
		switch rec.ID {
		case "T1":
			value("3")
		case "T2":
			value("1")
		case "T3":
			value("7")
		case "T4":
			rec.State, rec.ObservedAt = string(evidence.StateAvailable), &observed
			rec.Rows = []v1alpha1.EvidenceRow{{Label: "CrashLoopBackOff", Value: "2"}}
		case "T12":
			value("0")
		}
		tri.Records = append(tri.Records, rec)
	}
	tri.Findings = []v1alpha1.Finding{
		{Kind: v1alpha1.FindingCrashLoop, Evidence: []string{"T4", "T3"}},
		{Kind: v1alpha1.FindingReplicasNotReady, Evidence: []string{"T1", "T2"}},
	}
	tri.Logs = []v1alpha1.LogExcerpt{
		{ID: "L1", Pod: "demo-worker-abc", Container: "w", Previous: true, State: string(evidence.StateAvailable), Lines: 40,
			Patterns: []v1alpha1.LogPattern{{Count: 12, Sample: logSample}}},
		{ID: "L2", Pod: "demo-worker-def", Container: "w", State: string(evidence.StateError), ErrorClass: evidence.ClassForbidden},
	}
	return tri
}

// withStoredTriage stores storedTriage in the investigation.
func withStoredTriage(inc *v1alpha1.Incident) {
	if inv := inc.Status.Investigation; inv != nil {
		inv.Triage = storedTriage()
	}
}

// A conclusion that passes every check when the triage records are stored.
const plainConclusion = `{"hypotheses":[{"text":"The containers keep crashing.","evidence":["T4"],"confidence":"high"}],` +
	`"ruledOut":[{"text":"The workload was not scaled down.","evidence":["T1"]}]}`

func mustReconcile(t *testing.T, d *directAdvice, key client.ObjectKey) *v1alpha1.Advice {
	t.Helper()
	if err := d.reconcile(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	adv := d.get(key).Status.Investigation.Advice
	if adv == nil {
		t.Fatal("no advice written")
	}
	return adv
}

// TestAgentRounds: the rounds of reads end when the model says it is done,
// when it chooses nothing, when the reads are used up, after the last round,
// and when nothing is left to offer.
func TestAgentRounds(t *testing.T) {
	type read struct{ id, query, by string }
	for _, tc := range []struct {
		name     string
		scenario string
		agent    config.Agent
		plans    []string
		rounds   int32
		reads    []read
		// maxItems is the read limit of each plan request's schema.
		maxItems []string
	}{
		{
			name: "done", scenario: "no-procedure", agent: config.Agent{MaxRounds: 3, MaxReads: 6},
			plans:  []string{`{"reads":["queue.enqueue_rate"],"done":true}`},
			rounds: 1, reads: []read{{"E1", "queue.enqueue_rate", v1alpha1.RequestedByModel}},
			maxItems: []string{`"maxItems":3`},
		},
		{
			name: "an empty choice", scenario: "no-procedure", agent: config.Agent{MaxRounds: 3, MaxReads: 6},
			plans:  []string{`{"reads":["queue.enqueue_rate"],"done":false}`, `{"reads":[],"done":false}`},
			rounds: 2, reads: []read{{"E1", "queue.enqueue_rate", v1alpha1.RequestedByModel}},
			maxItems: []string{`"maxItems":3`, `"maxItems":3`},
		},
		{
			name: "the read limit", scenario: "no-procedure", agent: config.Agent{MaxRounds: 3, MaxReads: 4},
			plans: []string{
				`{"reads":["queue.enqueue_rate","queue.dequeue_rate","worker.ready_replicas"],"done":false}`,
				`{"reads":["worker.busy_ratio"],"done":false}`,
				`{"reads":["worker.busy_workers"],"done":false}`, // never asked for
			},
			rounds: 2, reads: []read{
				{"E1", "queue.enqueue_rate", v1alpha1.RequestedByModel}, {"E2", "queue.dequeue_rate", v1alpha1.RequestedByModel},
				{"E3", "worker.ready_replicas", v1alpha1.RequestedByModel}, {"E4", "worker.busy_ratio", v1alpha1.RequestedByModel},
			},
			maxItems: []string{`"maxItems":3`, `"maxItems":1`},
		},
		{
			name: "the round limit", scenario: "no-procedure", agent: config.Agent{MaxRounds: 2, MaxReads: 12},
			plans: []string{
				`{"reads":["queue.enqueue_rate"],"done":false}`,
				`{"reads":["queue.dequeue_rate"],"done":false}`,
				`{"reads":["worker.busy_workers"],"done":false}`, // never asked for
			},
			rounds: 2, reads: []read{
				{"E1", "queue.enqueue_rate", v1alpha1.RequestedByModel}, {"E2", "queue.dequeue_rate", v1alpha1.RequestedByModel},
			},
			maxItems: []string{`"maxItems":3`, `"maxItems":3`},
		},
		{
			// b-pool stores E1 to E8 and decides to read the pool by client:
			// the playbook's read is E9 and two entries are left to offer.
			name: "nothing unread", scenario: "b-pool", agent: config.Agent{MaxRounds: 3, MaxReads: 12},
			plans: []string{
				`{"reads":["database.pool_connections_in_use","worker.busy_workers"],"done":false}`,
				`{"reads":[],"done":true}`, // never asked for
			},
			rounds: 1, reads: []read{
				{"E9", "database.pool_connections_by_client", v1alpha1.RequestedByPlaybook},
				{"E10", "database.pool_connections_in_use", v1alpha1.RequestedByModel},
				{"E11", "worker.busy_workers", v1alpha1.RequestedByModel},
			},
			maxItems: []string{`"maxItems":3`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scripted{plans: tc.plans, conclude: plainConclusion}
			d := newAgentAdvice(t, tc.agent, model, agentValues())
			key := d.incident("inc-rounds", tc.scenario, withStoredTriage)
			adv := mustReconcile(t, d, key)

			if adv.State != v1alpha1.AdviceComplete || adv.Mode != v1alpha1.AdviceModeAgent || adv.Rounds != tc.rounds ||
				adv.PromptRevision != advisor.AgentPromptRevision() || adv.Model != "scripted" || adv.CompletedAt.Before(&adv.StartedAt) {
				t.Errorf("advice = %+v, want a Complete agent assessment of %d rounds", adv, tc.rounds)
			}
			var got []read
			for _, r := range adv.Reads {
				got = append(got, read{r.ID, r.QueryID, r.RequestedBy})
				if r.State != string(evidence.StateAvailable) {
					t.Errorf("read %+v is not available", r)
				}
			}
			if !slices.Equal(got, tc.reads) {
				t.Errorf("reads = %v, want %v", got, tc.reads)
			}
			want := []v1alpha1.AdviceHypothesis{{Text: "The containers keep crashing.", Evidence: []string{"T4"}, Confidence: v1alpha1.ConfidenceHigh}}
			if len(adv.Hypotheses) != 1 || adv.Hypotheses[0].Text != want[0].Text || !slices.Equal(adv.Hypotheses[0].Evidence, want[0].Evidence) ||
				adv.Hypotheses[0].Confidence != want[0].Confidence {
				t.Errorf("hypotheses = %+v, want %+v", adv.Hypotheses, want)
			}
			if len(adv.RuledOut) != 1 || adv.RuledOut[0].Text != "The workload was not scaled down." ||
				!slices.Equal(adv.RuledOut[0].Evidence, []string{"T1"}) || adv.RuledOut[0].Confidence != "" || adv.Dropped != 0 {
				t.Errorf("ruled out = %+v, dropped %d", adv.RuledOut, adv.Dropped)
			}

			asked := model.requests()
			var wantSteps []string
			for range tc.rounds {
				wantSteps = append(wantSteps, advisor.StepPlan)
			}
			wantSteps = append(wantSteps, advisor.StepConclude)
			if got := model.steps(); !slices.Equal(got, wantSteps) {
				t.Fatalf("model requests = %v, want %v", got, wantSteps)
			}
			// The reads made before each round: query → record ID.
			before := map[string]string{}
			for _, r := range adv.Reads {
				if r.RequestedBy == v1alpha1.RequestedByPlaybook {
					before[r.QueryID] = r.ID
				}
			}
			for i, limit := range tc.maxItems {
				req := asked[i]
				if !strings.Contains(req.schema, limit) {
					t.Errorf("round %d: schema %s lacks %s", i+1, req.schema, limit)
				}
				if line := fmt.Sprintf("Round %d of %d.\n", i+1, tc.agent.MaxRounds); !strings.HasPrefix(req.user, line) {
					t.Errorf("round %d: the message starts %q, want %q", i+1, firstLine(req.user), line)
				}
				// A query that was read is offered no more, and its record is shown.
				for query, id := range before {
					if strings.Contains(req.schema, `"`+query+`"`) || strings.Contains(req.user, "\n"+query+": ") {
						t.Errorf("round %d: %s is offered again", i+1, query)
					}
					if !strings.Contains(req.user, "\n"+id+" ") {
						t.Errorf("round %d: the message does not show %s:\n%s", i+1, id, req.user)
					}
				}
				for _, r := range adv.Reads {
					if strings.Contains(tc.plans[i], `"`+r.QueryID+`"`) {
						before[r.QueryID] = r.ID
					}
				}
				// The stored triage is part of what the model is shown.
				for _, want := range []string{"\nT4 Pods waiting, by reason", "Workload findings:\n", "Containers are restarting in a crash loop. (T4, T3)\n"} {
					if !strings.Contains(req.user, want) {
						t.Errorf("round %d: the message lacks %q:\n%s", i+1, want, req.user)
					}
				}
			}
			if last := asked[len(asked)-1]; strings.Contains(last.user, "Round ") {
				t.Errorf("the conclude message names a round:\n%s", last.user)
			}
		})
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// TestAgentPlaybookReadComesFirst: the read the decision points at is made
// before the model is asked anything, and the first plan request shows it.
func TestAgentPlaybookReadComesFirst(t *testing.T) {
	model := &scripted{plans: []string{`{"reads":[],"done":true}`}, conclude: plainConclusion}
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
	key := d.incident("inc-playbook-read", "b-pool", withStoredTriage)
	adv := mustReconcile(t, d, key)

	if len(adv.Reads) != 1 || adv.Reads[0].ID != "E9" || adv.Reads[0].RequestedBy != v1alpha1.RequestedByPlaybook ||
		adv.Reads[0].QueryID != "database.pool_connections_by_client" {
		t.Fatalf("reads = %+v, want the playbook's read E9 only", adv.Reads)
	}
	first := model.requests()[0]
	if !strings.Contains(first.user, "\nE9 Database pool connections by client") {
		t.Errorf("the first plan message does not show the playbook's read:\n%s", first.user)
	}
	if strings.Contains(first.schema, `"database.pool_connections_by_client"`) {
		t.Errorf("the playbook's read is offered again: %s", first.schema)
	}
}

// TestAgentNothingToChoose: the investigation and the playbook's read already
// cover the whole catalogue, so no round has anything to offer. The model is
// asked for the explanation only, and the assessment is stored as an agent's
// with no round: its mode says whose it is, and a read-back without rounds is
// not taken for a CRD that pruned the field.
func TestAgentNothingToChoose(t *testing.T) {
	model := &scripted{plans: []string{`{"reads":[],"done":true}`}, conclude: plainConclusion} // the plan is never asked for
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
	patches := d.countPatches(nil)
	// b-pool stores E1 to E8 and its decision reads the pool by client; with
	// the two entries stored here nothing of the catalogue is left.
	rest := []string{"database.pool_connections_in_use", "worker.busy_workers"}
	key := d.incident("inc-nothing-to-choose", "b-pool", func(inc *v1alpha1.Incident) {
		withStoredTriage(inc)
		inv := inc.Status.Investigation
		if inv == nil {
			return
		}
		observed := metav1.NewTime(captureEnd.Add(-30 * time.Second))
		for i, id := range rest {
			q, ok := d.know.Catalog.Query(id)
			if !ok {
				t.Fatalf("%s is not in the test catalogue", id)
			}
			inv.Evidence = append(inv.Evidence, v1alpha1.EvidenceRecord{
				ID: fmt.Sprintf("E%d", 9+i), QueryID: q.ID, Source: q.Source, Unit: q.Unit,
				State: string(evidence.StateAvailable), Value: "2", ObservedAt: &observed,
			})
		}
	})
	read := map[string]bool{"database.pool_connections_by_client": true}
	for _, r := range d.get(key).Status.Investigation.Evidence {
		read[r.QueryID] = true
	}
	if left := unread(d.know.Catalog, read); len(left) != 0 {
		t.Fatalf("test setup: %d catalogue entries are left to offer", len(left))
	}

	if err := d.reconcile(context.Background(), key); err != nil {
		t.Fatalf("reconcile: %v, want no error (and no ErrOldCRD)", err)
	}
	adv := d.get(key).Status.Investigation.Advice
	if adv == nil || adv.State != v1alpha1.AdviceComplete || adv.Mode != v1alpha1.AdviceModeAgent || adv.Rounds != 0 ||
		adv.PromptRevision != advisor.AgentPromptRevision() {
		t.Fatalf("advice = %+v, want a Complete agent assessment of no round", adv)
	}
	if len(adv.Reads) != 1 || adv.Reads[0].ID != "E11" || adv.Reads[0].RequestedBy != v1alpha1.RequestedByPlaybook {
		t.Errorf("reads = %+v, want the playbook's read E11 only", adv.Reads)
	}
	if len(adv.Hypotheses) != 1 || adv.Hypotheses[0].Confidence != v1alpha1.ConfidenceHigh || len(adv.RuledOut) != 1 {
		t.Errorf("hypotheses = %+v, ruled out = %+v", adv.Hypotheses, adv.RuledOut)
	}
	if got := model.steps(); !slices.Equal(got, []string{advisor.StepConclude}) {
		t.Fatalf("model requests = %v, want the conclusion only", got)
	}
	if asked := model.requests()[0]; strings.Contains(asked.user, "Round ") || !strings.Contains(asked.user, "\nE11 ") {
		t.Errorf("the conclude message names a round or lacks the playbook's read:\n%s", asked.user)
	}
	if got := testutil.ToFloat64(d.r.Metrics.assessments.WithLabelValues("Complete")); got != 1 {
		t.Errorf("Complete assessments counted = %v, want 1", got)
	}

	// Another event: the stored assessment is taken as written, although it
	// holds no rounds.
	if err := d.reconcile(context.Background(), key); err != nil {
		t.Fatalf("second reconcile: %v, want no error (and no ErrOldCRD)", err)
	}
	if got := model.steps(); len(got) != 1 {
		t.Errorf("model requests after another event = %v, want no more", got)
	}
	if n := patches.Load(); n != 1 {
		t.Errorf("status patches = %d, want one", n)
	}
}

// TestAgentCitesTriageAndLogs: with advisor.agent.logs the model is shown the
// available log excerpt; a hypothesis citing a triage record and one citing
// the excerpt are stored with their confidence. Without it no request holds
// log text and a hypothesis citing the excerpt is dropped.
func TestAgentCitesTriageAndLogs(t *testing.T) {
	conclusion := `{"hypotheses":[` +
		`{"text":"The containers keep crashing.","evidence":["T4","T3"],"confidence":"high"},` +
		`{"text":"The workload cannot reach a dependency.","evidence":["L1"],"confidence":"low"},` +
		`{"text":"Something else is wrong.","evidence":["T1"],"confidence":"certain"}],` +
		`"ruledOut":[{"text":"The workload was not scaled down.","evidence":["T1","T2"]}]}`
	for _, tc := range []struct {
		name       string
		logs       bool
		hypotheses []v1alpha1.AdviceHypothesis
		dropped    int32
	}{
		{"logs shown", true, []v1alpha1.AdviceHypothesis{
			{Text: "The containers keep crashing.", Evidence: []string{"T4", "T3"}, Confidence: v1alpha1.ConfidenceHigh},
			{Text: "The workload cannot reach a dependency.", Evidence: []string{"L1"}, Confidence: v1alpha1.ConfidenceLow},
		}, 1},
		{"logs withheld", false, []v1alpha1.AdviceHypothesis{
			{Text: "The containers keep crashing.", Evidence: []string{"T4", "T3"}, Confidence: v1alpha1.ConfidenceHigh},
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scripted{plans: []string{`{"reads":["queue.enqueue_rate"],"done":true}`}, conclude: conclusion}
			d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6, Logs: tc.logs}, model, agentValues())
			key := d.incident("inc-cites", "no-procedure", withStoredTriage)
			adv := mustReconcile(t, d, key)

			if adv.State != v1alpha1.AdviceComplete || adv.Dropped != tc.dropped {
				t.Errorf("advice = %+v, want Complete with %d dropped", adv, tc.dropped)
			}
			if len(adv.Hypotheses) != len(tc.hypotheses) {
				t.Fatalf("hypotheses = %+v, want %+v", adv.Hypotheses, tc.hypotheses)
			}
			for i, want := range tc.hypotheses {
				got := adv.Hypotheses[i]
				if got.Text != want.Text || !slices.Equal(got.Evidence, want.Evidence) || got.Confidence != want.Confidence {
					t.Errorf("hypothesis %d = %+v, want %+v", i+1, got, want)
				}
			}
			if len(adv.RuledOut) != 1 || !slices.Equal(adv.RuledOut[0].Evidence, []string{"T1", "T2"}) {
				t.Errorf("ruled out = %+v", adv.RuledOut)
			}
			asked := model.requests()
			if len(asked) != 2 {
				t.Fatalf("model requests = %v, want plan and conclude", model.steps())
			}
			for _, req := range asked {
				shown := strings.Contains(req.user, logSample) && strings.Contains(req.user, "Log excerpts.") &&
					strings.Contains(req.user, "\nL1 pod demo-worker-abc")
				hinted := strings.Contains(req.user, logSample) || strings.Contains(req.user, "Log excerpts") ||
					strings.Contains(req.user, "demo-worker-abc") || strings.Contains(req.schema, `"L1"`)
				switch {
				case tc.logs && !shown:
					t.Errorf("%s: the message lacks the excerpt:\n%s", req.step, req.user)
				case !tc.logs && hinted:
					t.Errorf("%s: the request holds log text or an excerpt ID:\n%s\n%s", req.step, req.user, req.schema)
				}
				// An excerpt that could not be read is never shown.
				if strings.Contains(req.user, "demo-worker-def") || strings.Contains(req.schema, `"L2"`) {
					t.Errorf("%s: the request holds the unread excerpt", req.step)
				}
			}
			if conclude := asked[1]; tc.logs && !strings.Contains(conclude.schema, `"L1"`) {
				t.Errorf("the conclude schema does not offer L1: %s", conclude.schema)
			}
		})
	}
}

// TestAgentModelFails: a failed plan or conclude call ends the assessment as
// Failed with the call's class; the reads made until then are kept.
func TestAgentModelFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  string
		steps []string
		reads int
	}{
		{"plan", advisor.StepPlan, []string{advisor.StepPlan}, 1},
		{"conclude", advisor.StepConclude, []string{advisor.StepPlan, advisor.StepConclude}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scripted{
				plans:    []string{`{"reads":["worker.busy_workers"],"done":true}`},
				conclude: plainConclusion, fail: map[string]bool{tc.fail: true},
			}
			d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
			key := d.incident("inc-fails", "b-pool", withStoredTriage)
			adv := mustReconcile(t, d, key)

			if adv.State != v1alpha1.AdviceFailed || adv.ErrorClass != evidence.ClassBadResponse || adv.Mode != v1alpha1.AdviceModeAgent ||
				adv.Rounds != 1 || len(adv.Hypotheses) != 0 || len(adv.RuledOut) != 0 {
				t.Errorf("advice = %+v, want a Failed/bad_response agent assessment of one round", adv)
			}
			if len(adv.Reads) != tc.reads || adv.Reads[0].RequestedBy != v1alpha1.RequestedByPlaybook {
				t.Errorf("reads = %+v, want %d, the playbook's first", adv.Reads, tc.reads)
			}
			if got := model.steps(); !slices.Equal(got, tc.steps) {
				t.Errorf("model requests = %v, want %v", got, tc.steps)
			}
			// The failed assessment is the assessment: the model is not asked again.
			if err := d.reconcile(context.Background(), key); err != nil {
				t.Fatal(err)
			}
			if got := model.steps(); !slices.Equal(got, tc.steps) {
				t.Errorf("model requests after another event = %v, want %v", got, tc.steps)
			}
		})
	}
}

// TestAgentNoEvidence: when no record is available after the rounds the model
// is not asked to conclude.
func TestAgentNoEvidence(t *testing.T) {
	model := &scripted{plans: []string{`{"reads":["queue.enqueue_rate","queue.dequeue_rate"],"done":true}`}, conclude: plainConclusion}
	// No stored triage and sources without data: every read is missing.
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, map[string]float64{})
	key := d.incident("inc-noevidence", "no-procedure", nil)
	adv := mustReconcile(t, d, key)

	if adv.State != v1alpha1.AdviceNoEvidence || adv.Mode != v1alpha1.AdviceModeAgent || adv.Rounds != 1 || len(adv.Reads) != 2 {
		t.Errorf("advice = %+v, want NoEvidence after one round and two reads", adv)
	}
	if got := model.steps(); !slices.Equal(got, []string{advisor.StepPlan}) {
		t.Errorf("model requests = %v, want the plan only", got)
	}
}

// TestAgentRejected: an answer of which no hypothesis passes the checks is
// Rejected, and nothing of it is stored, its ruled-out explanations included.
func TestAgentRejected(t *testing.T) {
	// Constructed: a text with a number, and a record that is not available.
	conclusion := `{"hypotheses":[` +
		`{"text":"Only 1 replica is ready.","evidence":["T2"],"confidence":"high"},` +
		`{"text":"The autoscaler is at its limit.","evidence":["T9"],"confidence":"medium"}],` +
		`"ruledOut":[{"text":"The workload was not scaled down.","evidence":["T1"]}]}`
	model := &scripted{plans: []string{`{"reads":[],"done":true}`}, conclude: conclusion}
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
	key := d.incident("inc-rejected", "no-procedure", withStoredTriage)
	adv := mustReconcile(t, d, key)

	if adv.State != v1alpha1.AdviceRejected || adv.Dropped != 2 || len(adv.Hypotheses) != 0 || len(adv.RuledOut) != 0 || adv.ErrorClass != "" {
		t.Errorf("advice = %+v, want Rejected with 2 dropped and nothing stored", adv)
	}
	if got := testutil.ToFloat64(d.r.Metrics.hypothesesDropped); got != 2 {
		t.Errorf("dropped hypotheses counted = %v, want 2", got)
	}
}

// TestAgentMetrics: the agent's calls are counted under their own step names.
func TestAgentMetrics(t *testing.T) {
	model := &scripted{
		plans:    []string{`{"reads":["queue.enqueue_rate"],"done":false}`, `{"reads":[],"done":true}`},
		conclude: plainConclusion,
	}
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
	key := d.incident("inc-metrics", "no-procedure", withStoredTriage)
	mustReconcile(t, d, key)

	m := d.r.Metrics
	if n := testutil.CollectAndCount(m.modelCallDuration, "olorin_advice_model_call_duration_seconds"); n != 2 {
		t.Errorf("model call duration series = %d, want 2 (plan and conclude)", n)
	}
	for step, calls := range map[string]float64{advisor.StepPlan: 2, advisor.StepConclude: 1} {
		// The scripted server reports 7 prompt and 3 completion tokens a call.
		if got := testutil.ToFloat64(m.tokens.WithLabelValues(step, "prompt")); got != 7*calls {
			t.Errorf("prompt tokens of %s = %v, want %v", step, got, 7*calls)
		}
		if got := testutil.ToFloat64(m.tokens.WithLabelValues(step, "completion")); got != 3*calls {
			t.Errorf("completion tokens of %s = %v, want %v", step, got, 3*calls)
		}
	}
	for _, step := range []string{advisor.StepReads, advisor.StepHypotheses} {
		if got := testutil.ToFloat64(m.tokens.WithLabelValues(step, "prompt")); got != 0 {
			t.Errorf("prompt tokens of %s = %v, want none: the agent makes no two-step call", step, got)
		}
	}
	if got := testutil.ToFloat64(m.assessments.WithLabelValues("Complete")); got != 1 {
		t.Errorf("Complete assessments = %v, want 1", got)
	}
}

// TestAgentBudget: one call gets at most a third of the budget, so a model
// that never answers a plan request fails the assessment well before the
// budget is used up.
func TestAgentBudget(t *testing.T) {
	model := &scripted{plans: []string{`{"reads":[],"done":true}`}, conclude: plainConclusion, hold: make(chan struct{})}
	t.Cleanup(func() { close(model.hold) })
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
	d.r.Budget = 3 * time.Second
	key := d.incident("inc-budget", "no-procedure", withStoredTriage)
	began := time.Now()
	adv := mustReconcile(t, d, key)

	if took := time.Since(began); took < 900*time.Millisecond || took > 2500*time.Millisecond {
		t.Errorf("the assessment took %v, want about a third of the 3s budget", took)
	}
	if adv.State != v1alpha1.AdviceFailed || adv.ErrorClass != evidence.ClassTimeout || adv.Rounds != 1 {
		t.Errorf("advice = %+v, want Failed/timeout in round one", adv)
	}
}

// TestAgentUnusableTriage: the agent starts from the stored triage, so a
// stored triage record that cannot be read back means no assessment, said
// once. The two-step assessment does not read triage and assesses the same
// Incident.
func TestAgentUnusableTriage(t *testing.T) {
	broken := func(inc *v1alpha1.Incident) {
		withStoredTriage(inc)
		if inv := inc.Status.Investigation; inv != nil {
			inv.Triage.Records[0].Value = "many"
		}
	}
	t.Run("agent", func(t *testing.T) {
		model := &scripted{plans: []string{`{"reads":[],"done":true}`}, conclude: plainConclusion}
		d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
		key := d.incident("inc-broken-triage", "a-scale", broken)
		var lines []string
		ctx := ctrl.LoggerInto(context.Background(), capture(&lines))
		for range 2 {
			if err := d.reconcile(ctx, key); err != nil {
				t.Fatal(err)
			}
		}
		if adv := d.get(key).Status.Investigation.Advice; adv != nil {
			t.Errorf("advice written: %+v", adv)
		}
		if got := model.steps(); len(got) != 0 {
			t.Errorf("model requests = %v, want none", got)
		}
		said := 0
		for _, l := range lines {
			if strings.Contains(l, "no assessment") {
				said++
			}
		}
		if said != 1 {
			t.Errorf("log lines about the missing assessment = %d in %q, want one", said, lines)
		}
	})
	t.Run("two-step", func(t *testing.T) {
		d := newDirectAdvice(t, "range-table.json")
		key := d.incident("inc-broken-triage", "a-scale", broken)
		if adv := mustReconcile(t, d, key); adv.State != v1alpha1.AdviceComplete || adv.Mode != "" {
			t.Errorf("advice = %+v, want the two-step assessment, Complete", adv)
		}
	})
}

// recording keeps the body of every request before handing it on.
type recording struct {
	next http.Handler
	mu   sync.Mutex
	got  [][]byte
}

func (r *recording) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	b, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.got = append(r.got, b)
	r.mu.Unlock()
	req.Body = io.NopCloser(bytes.NewReader(b))
	r.next.ServeHTTP(w, req)
}

// TestTwoStepIgnoresTriage: without advisor.agent the requests of an
// assessment are the same bytes whether or not the investigation stores
// triage records, findings and log excerpts.
func TestTwoStepIgnoresTriage(t *testing.T) {
	bodies := func(change func(*v1alpha1.Incident)) [][]byte {
		d := newDirectAdvice(t, "range-table.json")
		rec := &recording{next: replay(t)}
		d.model = newModel(t, rec)
		d.r.Advisor = &advisor.Client{URL: d.model.URL, Model: "recorded"}
		key := d.incident("inc-two-step", "b-pool", change)
		adv := mustReconcile(t, d, key)
		if adv.State != v1alpha1.AdviceComplete || adv.Mode != "" || adv.Rounds != 0 || adv.PromptRevision != advisor.PromptRevision() ||
			len(adv.RuledOut) != 0 {
			t.Errorf("advice = %+v, want the two-step assessment, Complete", adv)
		}
		for _, h := range adv.Hypotheses {
			if h.Confidence != "" {
				t.Errorf("hypothesis %+v carries a confidence", h)
			}
		}
		if got := d.model.requests(); !slices.Equal(got, []string{advisor.StepReads, advisor.StepHypotheses}) {
			t.Errorf("model requests = %v, want the two steps", got)
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.got
	}
	plain, withStored := bodies(nil), bodies(withStoredTriage)
	if len(plain) != 2 || len(withStored) != 2 {
		t.Fatalf("requests: %d without triage, %d with; want 2 and 2", len(plain), len(withStored))
	}
	for i := range plain {
		if !bytes.Equal(plain[i], withStored[i]) {
			t.Errorf("request %d differs:\nwithout triage %s\n   with triage %s", i+1, plain[i], withStored[i])
		}
		if bytes.Contains(withStored[i], []byte(logSample)) || bytes.Contains(withStored[i], []byte("T4")) {
			t.Errorf("request %d holds triage or log text: %s", i+1, withStored[i])
		}
	}
}

// stage4CRD is the chart's Incident CRD without the fields an agent's
// assessment adds to status.investigation.advice: what a cluster has when the
// CRD was not applied on upgrade from the previous version.
func stage4CRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := chartCRD(t)
	for i := range crd.Spec.Versions {
		status := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"]
		inv := status.Properties["investigation"]
		adv := inv.Properties["advice"]
		for _, field := range []string{"mode", "rounds", "ruledOut"} {
			if _, ok := adv.Properties[field]; !ok {
				t.Fatalf("test setup: the generated CRD has no status.investigation.advice.%s", field)
			}
			delete(adv.Properties, field)
		}
		hyp := adv.Properties["hypotheses"]
		if _, ok := hyp.Items.Schema.Properties["confidence"]; !ok {
			t.Fatal("test setup: the generated CRD has no confidence in advice.hypotheses")
		}
		delete(hyp.Items.Schema.Properties, "confidence")
		adv.Properties["hypotheses"] = hyp
		inv.Properties["advice"] = adv
		status.Properties["investigation"] = inv
		crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"] = status
	}
	return crd
}

// TestAgentOldCRD is Review Focus 4 for the agent: a CRD that knows the
// advice but prunes its mode stores an agent's assessment as if it were a
// two-step one. Every reconcile reports the old CRD, the model is asked once
// and nothing is counted as written.
func TestAgentOldCRD(t *testing.T) {
	_, c := envWithCRD(t, stage4CRD(t))
	know, err := LoadKnowledge(filepath.Join("testdata", "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	ns := testenv.Namespace(t, c)
	model := &scripted{plans: []string{`{"reads":[],"done":true}`},
		conclude: `{"hypotheses":[{"text":"The queue is growing.","evidence":["E1"],"confidence":"medium"}],"ruledOut":[]}`}
	m := newModel(t, model)
	inc := &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "inc-agent-oldcrd"},
		Spec: v1alpha1.IncidentSpec{
			Source: sourceName, Cluster: "demo", Environment: "staging", AlertName: alertName, Service: "demo-worker",
			Fingerprint: "inc-agent-oldcrd", StartsAt: metav1.NewTime(captureEnd.Add(-10 * time.Minute)), State: v1alpha1.StateFiring,
			FirstReceivedAt: metav1.NewTime(captureEnd), LastReceivedAt: metav1.NewTime(captureEnd),
		},
	}
	if err := c.Create(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	inc.Status.Investigation = scenarioInvestigation(t, know, "a-scale", ns)
	if err := c.Status().Update(context.Background(), inc); err != nil {
		t.Fatal(err)
	}

	cfg := configIn(ns)
	cfg.Advisor = &config.Advisor{Agent: &config.Agent{MaxRounds: 3, MaxReads: 6}}
	values := agentValues()
	r := &AdviceReconciler{
		Client: c, reader: c, Config: cfg, Knowledge: know,
		Sources: map[string]evidence.LiveSource{
			evidence.SourcePrometheus: &stub{name: evidence.SourcePrometheus, values: values},
			evidence.SourceKubernetes: &stub{name: evidence.SourceKubernetes, values: values},
		},
		Advisor: &advisor.Client{URL: m.URL, Model: "scripted"},
		Now:     time.Now, Metrics: NewMetrics(prometheus.NewRegistry()),
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inc)}
	for i := range 3 {
		if _, err := r.Reconcile(context.Background(), req); !errors.Is(err, ErrOldCRD) {
			t.Fatalf("reconcile %d: %v, want ErrOldCRD", i+1, err)
		}
	}
	if got := model.steps(); !slices.Equal(got, []string{advisor.StepPlan, advisor.StepConclude}) {
		t.Errorf("model requests = %v, want one plan and one conclude", got)
	}
	var stored v1alpha1.Incident
	if err := c.Get(context.Background(), req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if adv := stored.Status.Investigation.Advice; adv == nil || adv.Mode != "" {
		t.Fatalf("test setup: the API server stored %+v, want an advice without its mode", adv)
	}
	if got := testutil.ToFloat64(r.Metrics.assessments.WithLabelValues("Complete")); got != 0 {
		t.Errorf("assessments counted = %v, want 0", got)
	}
}

// TestUnreadIsCapped: a round offers the entries not read yet, in catalogue
// order, and no more than maxUnread of them. It needs no API server.
func TestUnreadIsCapped(t *testing.T) {
	var file strings.Builder
	file.WriteString("queries:\n")
	const entries = maxUnread + 8
	name := func(i int) string { return fmt.Sprintf("extra.q%02d", i) }
	for i := range entries {
		fmt.Fprintf(&file, "  - id: %s\n    unit: s\n    aggregate: last\n    description: Extra entry\n    source: prometheus\n    expr: up\n", name(i))
	}
	path := filepath.Join(t.TempDir(), "queries.yaml")
	if err := os.WriteFile(path, []byte(file.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := evidence.LoadCatalog(path)
	if err != nil {
		t.Fatal(err)
	}
	got := unread(cat, map[string]bool{name(0): true, name(5): true})
	if len(got) != maxUnread {
		t.Fatalf("offered = %d entries, want %d", len(got), maxUnread)
	}
	if got[0].ID != name(1) || got[4].ID != name(6) || got[maxUnread-1].ID != name(maxUnread+1) {
		t.Errorf("offered %s, %s … %s; want catalogue order without the entries read", got[0].ID, got[4].ID, got[maxUnread-1].ID)
	}
	all := map[string]bool{}
	for i := range entries {
		all[name(i)] = true
	}
	if got := unread(cat, all); len(got) != 0 {
		t.Errorf("offered %d entries when all are read", len(got))
	}
}

// TestAgentPrunedAdviceIsWrittenAgain: what an old CRD left of this
// controller's own write (the assessment without its mode, simulated here by
// storing exactly that while the write is still unconfirmed) is replaced by
// the kept assessment, not taken for someone else's.
func TestAgentPrunedAdviceIsWrittenAgain(t *testing.T) {
	model := &scripted{plans: []string{`{"reads":[],"done":true}`}, conclude: plainConclusion}
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
	patches := d.countPatches(func(n int32) error {
		if n == 1 {
			// Constructed: the API server refuses the first write.
			return apierrors.NewServiceUnavailable("injected")
		}
		return nil
	})
	key := d.incident("inc-pruned", "no-procedure", withStoredTriage)
	if err := d.reconcile(context.Background(), key); err == nil {
		t.Fatal("first reconcile: no error, want the injected write failure")
	}
	d.r.mu.Lock()
	left := d.r.kept[key].advice.DeepCopy()
	d.r.mu.Unlock()
	left.Mode, left.Rounds, left.RuledOut = "", 0, nil
	for i := range left.Hypotheses {
		left.Hypotheses[i].Confidence = ""
	}
	inc := d.get(key)
	inc.Status.Investigation.Advice = left
	if err := d.c.Status().Update(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}

	adv := mustReconcile(t, d, key)
	if adv.Mode != v1alpha1.AdviceModeAgent || adv.Rounds != 1 || len(adv.RuledOut) != 1 || adv.Hypotheses[0].Confidence != v1alpha1.ConfidenceHigh {
		t.Errorf("advice = %+v, want the whole agent assessment", adv)
	}
	if n := patches.Load(); n != 2 {
		t.Errorf("status patches = %d, want the failed one and one write", n)
	}
	if got := model.steps(); !slices.Equal(got, []string{advisor.StepPlan, advisor.StepConclude}) {
		t.Errorf("model requests = %v, want one assessment", got)
	}
	// Nothing is left to do.
	if err := d.reconcile(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if n := patches.Load(); n != 2 {
		t.Errorf("status patches after another event = %d, want no more", n)
	}
}
