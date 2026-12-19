package investigate

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/config"
)

// numbered is a constructed two-step model: it chooses no read and explains
// with one hypothesis whose text says which assessment it is ("Answer one.",
// "Answer two.", …), so a stored hypothesis shows which assessment was
// written. onAsked, when set, runs once, while the first request waits.
type numbered struct {
	onAsked func()
	once    sync.Once
	mu      sync.Mutex
	answers int
}

var ordinals = []string{"one", "two", "three", "four"}

func (n *numbered) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if n.onAsked != nil {
		n.once.Do(n.onAsked)
	}
	byStep(answering(`{"reads":[]}`), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		text := "Answer " + ordinals[min(n.answers, len(ordinals)-1)] + "."
		n.answers++
		n.mu.Unlock()
		answering(`{"hypotheses":[{"text":"`+text+`","evidence":["E1"]}]}`).ServeHTTP(w, r)
	})).ServeHTTP(w, r)
}

// newNumberedAdvice is a direct two-step advice controller asking model.
func newNumberedAdvice(t *testing.T, model *numbered) *directAdvice {
	t.Helper()
	d := newDirectAdvice(t, "range-table.json")
	d.model = newModel(t, model)
	d.r.Advisor = &advisor.Client{URL: d.model.URL, Model: "constructed"}
	return d
}

// countPatches makes the controller write through a client that counts the
// status patches it sends; each goes through before when that is set.
func (d *directAdvice) countPatches(before func(n int32) error) *atomic.Int32 {
	var patches atomic.Int32
	d.r.Client = interceptor.NewClient(d.w, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			n := patches.Add(1)
			if before != nil {
				if err := before(n); err != nil {
					return err
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
	})
	return &patches
}

// replaceInvestigation stores what a re-investigation would: the stored
// investigation without its assessment, changed by change. The tests simulate
// the investigation controller this way.
func (d *directAdvice) replaceInvestigation(key client.ObjectKey, change func(*v1alpha1.Investigation)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var inc v1alpha1.Incident
		if err := d.c.Get(context.Background(), key, &inc); err != nil {
			return err
		}
		inv := inc.Status.Investigation.DeepCopy()
		inv.Advice = nil
		change(inv)
		inc.Status.Investigation = inv
		return d.c.Status().Update(context.Background(), &inc)
	})
}

// secondRun is a re-investigation ten seconds after the first.
func secondRun(inv *v1alpha1.Investigation) {
	at := metav1.NewTime(inv.StartedAt.Add(10 * time.Second))
	inv.StartedAt, inv.CompletedAt, inv.Run, inv.Request = at, at, 2, "r1"
}

func hypothesisTexts(adv *v1alpha1.Advice) []string {
	var texts []string
	for _, h := range adv.Hypotheses {
		texts = append(texts, h.Text)
	}
	return texts
}

// TestAdviceOfReplacedInvestigationIsDropped is Review Focus 3: while the
// model works on the first investigation, a re-investigation replaces it. The
// finished assessment is of an investigation that is gone: it is not written
// and not kept, and the investigation now stored is assessed instead.
func TestAdviceOfReplacedInvestigationIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1alpha1.Investigation)
	}{
		{"another run", secondRun},
		// The run number alone does not identify an investigation: one written
		// by an operator that does not count runs still has its own start.
		{"another start, the same run", func(inv *v1alpha1.Investigation) {
			at := metav1.NewTime(inv.StartedAt.Add(10 * time.Second))
			inv.StartedAt, inv.CompletedAt = at, at
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d *directAdvice
			var key client.ObjectKey
			model := &numbered{onAsked: func() {
				if err := d.replaceInvestigation(key, tc.change); err != nil {
					t.Errorf("replace the investigation: %v", err)
				}
			}}
			d = newNumberedAdvice(t, model)
			patches := d.countPatches(nil)
			key = d.incident("inc-replaced", "a-scale", nil)
			first := d.get(key).Status.Investigation.StartedAt

			var lines []string
			if err := d.reconcile(ctrl.LoggerInto(context.Background(), capture(&lines)), key); err != nil {
				t.Fatal(err)
			}
			inv := d.get(key).Status.Investigation
			if inv.StartedAt.Equal(&first) {
				t.Fatal("test setup: the investigation was not replaced")
			}
			if inv.Advice == nil || inv.Advice.State != v1alpha1.AdviceComplete {
				t.Fatalf("advice = %+v, want the new investigation assessed", inv.Advice)
			}
			if got := hypothesisTexts(inv.Advice); !slices.Equal(got, []string{"Answer two."}) {
				t.Errorf("hypotheses = %q, want the second assessment's", got)
			}
			if inv.Advice.StartedAt.Before(&inv.StartedAt) {
				t.Errorf("the assessment started %v, before its investigation %v", inv.Advice.StartedAt, inv.StartedAt)
			}
			want := []string{advisor.StepReads, advisor.StepHypotheses, advisor.StepReads, advisor.StepHypotheses}
			if got := d.model.requests(); !slices.Equal(got, want) {
				t.Errorf("model requests = %v, want two assessments", got)
			}
			if n := patches.Load(); n != 1 {
				t.Errorf("status patches = %d, want one: the first assessment is never sent", n)
			}
			if !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "assessment dropped") }) {
				t.Errorf("the drop is not logged: %q", lines)
			}
			d.r.mu.Lock()
			kept := len(d.r.kept)
			d.r.mu.Unlock()
			if kept != 0 {
				t.Errorf("assessments kept = %d, want none", kept)
			}
			// Nothing is left to do.
			if err := d.reconcile(context.Background(), key); err != nil {
				t.Fatal(err)
			}
			if got := d.model.requests(); len(got) != 4 {
				t.Errorf("model requests after another event = %v, want no more", got)
			}
		})
	}
}

// onFirst runs once, while the first request waits, and hands every request
// on to next.
func onFirst(once func(), next http.Handler) http.Handler {
	var first sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(once)
		next.ServeHTTP(w, r)
	})
}

// TestAgentAdviceOfReplacedInvestigationIsDropped is the same race for the
// agent: the re-investigation arrives while the model chooses the reads of
// the first round. The reads and the conclusion made for the investigation
// that is gone are not written; the second assessment starts over, so what is
// stored holds the read the second plan chose and not the first plan's.
func TestAgentAdviceOfReplacedInvestigationIsDropped(t *testing.T) {
	model := &scripted{
		plans: []string{
			`{"reads":["queue.enqueue_rate"],"done":true}`,
			`{"reads":["queue.dequeue_rate"],"done":true}`,
		},
		conclude: plainConclusion,
	}
	d := newAgentAdvice(t, config.Agent{MaxRounds: 3, MaxReads: 6}, model, agentValues())
	var key client.ObjectKey
	d.model = newModel(t, onFirst(func() {
		if err := d.replaceInvestigation(key, secondRun); err != nil {
			t.Errorf("replace the investigation: %v", err)
		}
	}, model))
	d.r.Advisor = &advisor.Client{URL: d.model.URL, Model: "scripted"}
	patches := d.countPatches(nil)
	key = d.incident("inc-agent-replaced", "no-procedure", withStoredTriage)

	var lines []string
	if err := d.reconcile(ctrl.LoggerInto(context.Background(), capture(&lines)), key); err != nil {
		t.Fatal(err)
	}
	inv := d.get(key).Status.Investigation
	if inv.Run != 2 {
		t.Fatalf("test setup: the stored investigation is run %d, want the re-investigation", inv.Run)
	}
	adv := inv.Advice
	if adv == nil || adv.State != v1alpha1.AdviceComplete || adv.Mode != v1alpha1.AdviceModeAgent || adv.Rounds != 1 {
		t.Fatalf("advice = %+v, want run 2 assessed by the agent in one round", adv)
	}
	if len(adv.Reads) != 1 || adv.Reads[0].ID != "E1" || adv.Reads[0].QueryID != "queue.dequeue_rate" ||
		adv.Reads[0].RequestedBy != v1alpha1.RequestedByModel {
		t.Errorf("reads = %+v, want only the second plan's choice, numbered from E1", adv.Reads)
	}
	if got := hypothesisTexts(adv); !slices.Equal(got, []string{"The containers keep crashing."}) {
		t.Errorf("hypotheses = %q", got)
	}
	if adv.StartedAt.Before(&inv.StartedAt) {
		t.Errorf("the assessment started %v, before its investigation %v", adv.StartedAt, inv.StartedAt)
	}
	want := []string{advisor.StepPlan, advisor.StepConclude, advisor.StepPlan, advisor.StepConclude}
	if got := model.steps(); !slices.Equal(got, want) {
		t.Fatalf("model requests = %v, want two assessments", got)
	}
	// The second assessment is not shown what the first one read.
	if second := model.requests()[2]; strings.Contains(second.user, "\nE1 ") || !strings.Contains(second.schema, `"queue.enqueue_rate"`) {
		t.Errorf("the second assessment starts from the first one's read:\n%s\n%s", second.user, second.schema)
	}
	if n := patches.Load(); n != 1 {
		t.Errorf("status patches = %d, want one: the first assessment is never sent", n)
	}
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, "assessment dropped") }) {
		t.Errorf("the drop is not logged: %q", lines)
	}
	d.r.mu.Lock()
	kept := len(d.r.kept)
	d.r.mu.Unlock()
	if kept != 0 {
		t.Errorf("assessments kept = %d, want none", kept)
	}
	// Nothing is left to do.
	if err := d.reconcile(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	if got := model.steps(); len(got) != 4 {
		t.Errorf("model requests after another event = %v, want no more", got)
	}
}

// TestKeptAdviceOfReplacedInvestigationIsDropped: the write of a finished
// assessment fails (constructed) and the investigation is replaced before the
// retry. The kept assessment is dropped and the new investigation assessed.
func TestKeptAdviceOfReplacedInvestigationIsDropped(t *testing.T) {
	d := newNumberedAdvice(t, &numbered{})
	patches := d.countPatches(func(n int32) error {
		if n == 1 {
			// Constructed: the API server refuses the first write.
			return apierrors.NewServiceUnavailable("injected")
		}
		return nil
	})
	key := d.incident("inc-kept-replaced", "a-scale", nil)
	if err := d.reconcile(context.Background(), key); err == nil {
		t.Fatal("first reconcile: no error, want the injected write failure")
	}
	if err := d.replaceInvestigation(key, secondRun); err != nil {
		t.Fatal(err)
	}
	if err := d.reconcile(context.Background(), key); err != nil {
		t.Fatal(err)
	}

	inv := d.get(key).Status.Investigation
	if inv.Run != 2 || inv.Advice == nil {
		t.Fatalf("investigation = run %d, advice %+v; want run 2 assessed", inv.Run, inv.Advice)
	}
	if got := hypothesisTexts(inv.Advice); !slices.Equal(got, []string{"Answer two."}) {
		t.Errorf("hypotheses = %q, want the second assessment's", got)
	}
	if n := patches.Load(); n != 2 {
		t.Errorf("status patches = %d, want the failed one and one write", n)
	}
}

// TestAdviceReplacedRightAfterWrite: a re-investigation replaces the
// investigation between the controller's write and its read-back, so the
// read-back finds no advice. That is not an old CRD pruning the field: the
// new investigation is assessed and nothing is reported.
func TestAdviceReplacedRightAfterWrite(t *testing.T) {
	d := newNumberedAdvice(t, &numbered{})
	var key client.ObjectKey
	var patches atomic.Int32
	d.r.Client = interceptor.NewClient(d.w, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := c.SubResource(sub).Patch(ctx, obj, p, opts...); err != nil {
				return err
			}
			if patches.Add(1) == 1 {
				return d.replaceInvestigation(key, secondRun)
			}
			return nil
		},
	})
	key = d.incident("inc-replaced-after", "a-scale", nil)
	if err := d.reconcile(context.Background(), key); err != nil {
		t.Fatalf("reconcile: %v, want no error (and no ErrOldCRD)", err)
	}

	inv := d.get(key).Status.Investigation
	if inv.Run != 2 || inv.Advice == nil {
		t.Fatalf("investigation = run %d, advice %+v; want run 2 assessed", inv.Run, inv.Advice)
	}
	if got := hypothesisTexts(inv.Advice); !slices.Equal(got, []string{"Answer two."}) {
		t.Errorf("hypotheses = %q, want the second assessment's", got)
	}
	if n := patches.Load(); n != 2 {
		t.Errorf("status patches = %d, want one for each investigation", n)
	}
	// Only what stayed stored is counted as written.
	if got := testutil.ToFloat64(d.r.Metrics.assessments.WithLabelValues("Complete")); got != 1 {
		t.Errorf("Complete assessments counted = %v, want 1", got)
	}
	want := []string{advisor.StepReads, advisor.StepHypotheses, advisor.StepReads, advisor.StepHypotheses}
	if got := d.model.requests(); !slices.Equal(got, want) {
		t.Errorf("model requests = %v, want two assessments", got)
	}
}

// TestAdviceWriteConflict: the Incident changes between the controller's read
// and its write, so the API server refuses the write (a real conflict: the
// patch carries the resource version it was made from). The assessment is
// kept and written on the next attempt; the model is not asked again.
func TestAdviceWriteConflict(t *testing.T) {
	d := newNumberedAdvice(t, &numbered{})
	var key client.ObjectKey
	patches := d.countPatches(func(n int32) error {
		if n != 1 {
			return nil
		}
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			inc := d.get(key)
			inc.Labels = map[string]string{"touched": "yes"}
			return d.c.Update(context.Background(), &inc)
		})
	})
	key = d.incident("inc-conflict", "a-scale", nil)

	res, err := d.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("reconcile: %v, want a requeue without an error", err)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("result = %+v, want a requeue", res)
	}
	if adv := d.get(key).Status.Investigation.Advice; adv != nil {
		t.Fatalf("advice written despite the conflict: %+v", adv)
	}
	if n := patches.Load(); n != 1 {
		t.Fatalf("status patches = %d, want the refused one", n)
	}

	res, err = d.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("second reconcile: %+v, %v; want done", res, err)
	}
	inc := d.get(key)
	if adv := inc.Status.Investigation.Advice; adv == nil || !slices.Equal(hypothesisTexts(adv), []string{"Answer one."}) {
		t.Errorf("advice = %+v, want the kept first assessment", adv)
	}
	if inc.Labels["touched"] != "yes" {
		t.Errorf("labels = %v: the other writer's change is lost", inc.Labels)
	}
	if n := patches.Load(); n != 2 {
		t.Errorf("status patches = %d, want the refused one and one write", n)
	}
	if got := d.model.requests(); !slices.Equal(got, []string{advisor.StepReads, advisor.StepHypotheses}) {
		t.Errorf("model requests = %v, want one pair", got)
	}
}

// TestAdviceUnassessablePerRun: "cannot be assessed" is known per
// investigation. A re-investigation that still cannot be assessed is said
// once more, and one that can be is assessed.
func TestAdviceUnassessablePerRun(t *testing.T) {
	d := newNumberedAdvice(t, &numbered{})
	current := d.know.Catalog.Revision()
	other := func(inc *v1alpha1.Incident) {
		if inv := inc.Status.Investigation; inv != nil {
			inv.CatalogRevision = "sha256:000000000000"
		}
	}
	key := d.incident("inc-per-run", "a-scale", other)
	var lines []string
	ctx := ctrl.LoggerInto(context.Background(), capture(&lines))
	said := func() int {
		n := 0
		for _, l := range lines {
			if strings.Contains(l, "no assessment") {
				n++
			}
		}
		return n
	}
	reconcileTwice := func() {
		t.Helper()
		for range 2 {
			if err := d.reconcile(ctx, key); err != nil {
				t.Fatal(err)
			}
		}
	}

	reconcileTwice()
	if n := said(); n != 1 {
		t.Fatalf("log lines about the missing assessment = %d, want one for the first run", n)
	}
	if err := d.replaceInvestigation(key, secondRun); err != nil {
		t.Fatal(err)
	}
	reconcileTwice()
	if n := said(); n != 2 {
		t.Errorf("log lines about the missing assessment = %d, want one more for the second run", n)
	}
	if got := d.model.requests(); len(got) != 0 {
		t.Fatalf("model requests = %v, want none", got)
	}

	err := d.replaceInvestigation(key, func(inv *v1alpha1.Investigation) {
		at := metav1.NewTime(inv.StartedAt.Add(10 * time.Second))
		inv.StartedAt, inv.CompletedAt, inv.Run, inv.Request, inv.CatalogRevision = at, at, 3, "r2", current
	})
	if err != nil {
		t.Fatal(err)
	}
	reconcileTwice()
	inv := d.get(key).Status.Investigation
	if inv.Run != 3 || inv.Advice == nil || inv.Advice.State != v1alpha1.AdviceComplete {
		t.Errorf("investigation = run %d, advice %+v; want run 3 assessed", inv.Run, inv.Advice)
	}
	if n := said(); n != 2 {
		t.Errorf("log lines about the missing assessment = %d, want no more: %s", n, fmt.Sprint(lines))
	}
}
