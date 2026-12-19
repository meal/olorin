package investigate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
)

const (
	// maxAssessments is how many assessments run at once: a model server
	// is usually one GPU.
	maxAssessments = 2
	// maxUnread is how many unread catalogue entries step one offers.
	maxUnread = 32
	// maxModelReads is how many reads the model may choose; nothing has been
	// measured when no playbook matched, so it may choose more then.
	maxModelReads            = 2
	maxModelReadsNoProcedure = 4
)

// AdviceReconciler asks the Advisor about each investigation of a firing
// Incident once and patches the result into status.investigation.advice,
// touching no other field. Before asking, it makes the read the stored
// decision points at; the model may then choose a few more reads and is asked
// for hypotheses. With advisor.agent configured the model chooses reads in
// several rounds instead (advice_agent.go). Nothing it does changes the
// decision.
//
// An assessment belongs to the investigation it read. A re-investigation
// replaces status.investigation as a whole; an assessment that finishes after
// that is dropped, and the investigation now stored is assessed.
type AdviceReconciler struct {
	Client client.Client
	// Config names the target of each service, as for the investigation
	// controller, and supplies the budget when Budget is 0.
	Config    *config.Config
	Knowledge *Knowledge
	// Sources answer catalogue queries, as for the investigation controller.
	Sources map[string]evidence.LiveSource
	Advisor *advisor.Client
	// Budget bounds the model's calls and its reads; 0 → the configured
	// advisor budget, or 90s.
	Budget  time.Duration
	Now     func() time.Time
	Metrics *Metrics // nil → unregistered metrics

	// reader reads around the cache, which may not show this controller's
	// own latest write yet.
	reader client.Reader
	// queryTimeout bounds one read; 0 → 5s.
	queryTimeout time.Duration

	once  sync.Once
	model *advisor.Client // Advisor, reporting token usage to Metrics

	// kept holds finished assessments whose write is not confirmed, so that a
	// retry only writes: within one process the model is asked once for one
	// investigation. (After a restart it is asked again for an agent's
	// assessment that an old CRD stored without its mode; see lostMode.)
	// unusable holds each investigation found not assessable, so that it is
	// logged once. Both lose an entry when its Incident is gone.
	mu       sync.Mutex
	kept     map[types.NamespacedName]keptAdvice
	unusable map[types.NamespacedName]assessed
}

// assessed names the investigation an assessment was made of, or refused
// for: the Incident and which of its investigations.
type assessed struct {
	uid types.UID
	run run
}

type keptAdvice struct {
	assessed
	advice *v1alpha1.Advice
	// repairs: the assessment was made to replace a stored one that an old
	// CRD left without its mode (lostMode), and may overwrite that.
	repairs bool
}

// run identifies one investigation of an Incident: its number and the time
// it started. The number alone would not tell apart two investigations
// written by an operator that does not count them.
type run struct {
	startedAt time.Time
	number    int
}

// runOf identifies the stored investigation inv.
func runOf(inv *v1alpha1.Investigation) run {
	return run{startedAt: inv.StartedAt.Time, number: RunOf(inv)}
}

func (a run) is(b run) bool { return a.number == b.number && a.startedAt.Equal(b.startedAt) }

func (a assessed) is(b assessed) bool { return a.uid == b.uid && a.run.is(b.run) }

// subject names the investigation inc stores now.
func subject(inc *v1alpha1.Incident) assessed {
	return assessed{uid: inc.UID, run: runOf(inc.Status.Investigation)}
}

// SetupWithManager runs the controller on every Incident event: an
// investigation arrives as a status write, which changes no generation.
// Whether there is anything to do is decided in Reconcile.
func (r *AdviceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Config == nil || r.Knowledge == nil || r.Advisor == nil {
		return errors.New("advice controller needs configuration, knowledge and an advisor")
	}
	r.once.Do(r.defaults)
	r.reader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		Named("advice").
		For(&v1alpha1.Incident{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxAssessments}).
		Complete(r)
}

func (r *AdviceReconciler) defaults() {
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Metrics == nil {
		r.Metrics = NewMetrics(prometheus.NewRegistry())
	}
	if r.Budget <= 0 {
		r.Budget = config.DefaultAdvisorBudget
		if r.Config != nil && r.Config.Advisor != nil && r.Config.Advisor.Budget > 0 {
			r.Budget = r.Config.Advisor.Budget
		}
	}
	model := *r.Advisor
	next, metrics := model.OnUsage, r.Metrics
	model.OnUsage = func(step string, prompt, completion int) {
		metrics.usage(step, prompt, completion)
		if next != nil {
			next(step, prompt, completion)
		}
	}
	r.model = &model
	r.kept = map[types.NamespacedName]keptAdvice{}
	r.unusable = map[types.NamespacedName]assessed{}
}

// agent is the agent's configuration, nil for the two-step assessment.
func (r *AdviceReconciler) agent() *config.Agent {
	if r.Config == nil || r.Config.Advisor == nil {
		return nil
	}
	return r.Config.Advisor.Agent
}

// adviceDue reports whether inc still needs its assessment: it is firing,
// not superseded, investigated with a known target, and has no advice.
func adviceDue(inc *v1alpha1.Incident) bool {
	inv := inc.Status.Investigation
	if inc.Spec.State != v1alpha1.StateFiring || inv == nil || inv.Advice != nil ||
		meta.IsStatusConditionTrue(inc.Status.Conditions, v1alpha1.ConditionSuperseded) {
		return false
	}
	switch inv.Outcome {
	case v1alpha1.OutcomeComplete, v1alpha1.OutcomePartial, v1alpha1.OutcomeNoProcedure:
		return true
	}
	return false
}

// lostMode reports whether adv is an agent's assessment that an old CRD
// stored without its mode: it carries the agent's prompt revision, which no
// two-step assessment does, and no mode, which every agent's has. What is
// stored tells this, so a restart need not remember it.
func lostMode(adv *v1alpha1.Advice) bool {
	return adv != nil && adv.Mode == "" && adv.PromptRevision == advisor.AgentPromptRevision()
}

// repairDue reports whether inc holds such an assessment and this operator
// would make an agent's again: the agent is configured and the Incident is
// firing and not superseded. The assessment is made again, not mended: the
// rounds, what was ruled out and the confidences are gone with the mode.
func (r *AdviceReconciler) repairDue(inc *v1alpha1.Incident) bool {
	return r.agent() != nil && investigable(inc) && inc.Status.Investigation != nil &&
		lostMode(inc.Status.Investigation.Advice)
}

// probeMode asks the API server, with a dry run that stores nothing, whether
// it would keep the mode of an agent's assessment in inc. It returns
// ErrOldCRD while the Incident CRD would drop it: nothing is assessed and
// nothing replaced on such a CRD, since the result would lose its mode again.
func (r *AdviceReconciler) probeMode(ctx context.Context, inc *v1alpha1.Incident) error {
	trial := inc.DeepCopy()
	trial.Status.Investigation.Advice.Mode = v1alpha1.AdviceModeAgent
	if err := r.Client.Status().Patch(ctx, trial, client.MergeFrom(inc.DeepCopy()), client.DryRunAll); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // the read that follows finds the same
		}
		return fmt.Errorf("ask whether the Incident CRD stores an agent's assessment: %w", err)
	}
	if inv := trial.Status.Investigation; inv == nil || inv.Advice == nil || inv.Advice.Mode != v1alpha1.AdviceModeAgent {
		return fmt.Errorf("status.investigation.advice.mode would be dropped, so the stored assessment, "+
			"an agent's that lost its mode, is not made again: %w", ErrOldCRD)
	}
	return nil
}

// Reconcile writes the assessment kept from an earlier attempt whose write
// failed, whatever the Incident's state, or assesses the Incident if it is
// due, or again if what is stored is an agent's assessment without its mode.
func (r *AdviceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.once.Do(r.defaults)
	key := req.NamespacedName
	var inc v1alpha1.Incident
	if err := r.Client.Get(ctx, key, &inc); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !r.hasKept(key) {
		if !adviceDue(&inc) && !r.repairDue(&inc) {
			return ctrl.Result{}, nil
		}
		// Known not to be assessable: not read again, not logged again.
		if _, why := r.usable(&inc); why != "" && r.noted(key, subject(&inc)) {
			return ctrl.Result{}, nil
		}
	}
	// An assessment whose investigation was replaced meanwhile is dropped and
	// the new investigation assessed at once. An episode has at most
	// MaxInvestigationRuns investigations, so this ends.
	for range v1alpha1.MaxInvestigationRuns {
		res, replaced, err := r.attempt(ctx, key)
		if !replaced {
			return res, err
		}
	}
	return ctrl.Result{RequeueAfter: conflictRetry}, nil
}

// attempt writes the assessment kept for key or, when none is kept and the
// Incident is due, assesses it and writes that. replaced reports that the
// assessment was dropped because its investigation is no longer the stored
// one; the stored one has not been looked at yet.
func (r *AdviceReconciler) attempt(ctx context.Context, key types.NamespacedName) (res ctrl.Result, replaced bool, err error) {
	// The cache may not show the advice just written, or the investigation
	// that replaced the one assessed; confirm on the server.
	inc, err := r.fresh(ctx, key)
	if inc == nil || err != nil {
		return ctrl.Result{}, false, err
	}
	k, ok := r.keptFor(key, inc.UID)
	if !ok {
		repairs := r.repairDue(inc)
		if !adviceDue(inc) && !repairs {
			return ctrl.Result{}, false, nil
		}
		b, why := r.usable(inc)
		if why != "" {
			if r.note(key, subject(inc)) {
				ctrl.LoggerFrom(ctx).Info("no assessment: "+why, "outcome", inc.Status.Investigation.Outcome)
			}
			return ctrl.Result{}, false, nil
		}
		if repairs {
			// Before the model is asked: on a CRD that is still old the
			// answer would be stored without its mode like the one before.
			if err := r.probeMode(ctx, inc); err != nil {
				return ctrl.Result{}, false, err
			}
		}
		k = keptAdvice{assessed: subject(inc), advice: r.assess(ctx, inc, b), repairs: repairs}
		r.keep(key, k)
		// The assessment took its time: the Incident is read again, so that
		// the write goes into what is stored now.
		if inc, err = r.fresh(ctx, key); inc == nil || err != nil {
			return ctrl.Result{}, false, err
		}
		if inc.UID != k.uid {
			// Another Incident of that name: nothing of the old one is written.
			r.forget(key)
			return ctrl.Result{}, false, nil
		}
	}
	switch inv := inc.Status.Investigation; {
	case inv == nil:
		// Nothing to write it into; it stays kept until the Incident is gone.
		return ctrl.Result{}, false, nil
	case !runOf(inv).is(k.run):
		// The run guard: the assessment is of an investigation that is gone.
		r.dropReplaced(ctx, key, k.run, inv)
		return ctrl.Result{}, true, nil
	case inv.Advice != nil && !pruned(inv.Advice, k.advice) && (!k.repairs || !lostMode(inv.Advice)):
		// Someone else's assessment, or this one already stored.
		r.forget(key)
		return ctrl.Result{}, false, nil
	}
	return r.write(ctx, key, inc, k.advice)
}

// dropReplaced discards the assessment kept for key: it is of the
// investigation was, and the Incident now stores inv.
func (r *AdviceReconciler) dropReplaced(ctx context.Context, key types.NamespacedName, was run, inv *v1alpha1.Investigation) {
	r.drop(key)
	ctrl.LoggerFrom(ctx).Info("assessment dropped: its investigation was replaced",
		"assessedRun", was.number, "storedRun", RunOf(inv))
}

// pruned reports whether stored is what an old CRD left of kept: this
// controller's own write of it, without the mode. It is then written again,
// which reports the old CRD each time and stores the whole assessment once
// the CRD has been replaced. It needs the kept assessment; without one, after
// a restart, lostMode recognises what is stored.
func pruned(stored, kept *v1alpha1.Advice) bool {
	return stored.Mode != kept.Mode && stored.Model == kept.Model && stored.State == kept.State &&
		stored.StartedAt.Truncate(time.Second).Equal(kept.StartedAt.Truncate(time.Second))
}

// fresh reads the Incident from the API server, around the cache. It returns
// nil without an error when the Incident is gone; what was held for it is
// then forgotten.
func (r *AdviceReconciler) fresh(ctx context.Context, key types.NamespacedName) (*v1alpha1.Incident, error) {
	reader := r.reader
	if reader == nil {
		reader = r.Client
	}
	var inc v1alpha1.Incident
	if err := reader.Get(ctx, key, &inc); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return nil, client.IgnoreNotFound(err)
	}
	return &inc, nil
}

// basis is what an assessment reads from: the stored evidence of the
// investigation, and the target and window of new reads. The target comes
// from configuration and the window is one Window could have produced; status
// supplies neither unchecked, since both are substituted into queries.
type basis struct {
	stored []evidence.Evidence
	target evidence.Target
	window evidence.Window
	// agent is the model's view of the investigation an agent's assessment
	// starts from; nil for the two-step assessment, which is shown neither
	// triage records, findings nor logs.
	agent *advisor.AgentInput
}

// usable returns the basis of inc's assessment, or why this operator does not
// assess it: the service is not configured, the stored target is not the
// configured one, the window is missing (a record written before windows were
// stored for every known target) or one Window never produces, the evidence
// was read with another catalogue, or, for the agent, the stored triage
// cannot be read back.
func (r *AdviceReconciler) usable(inc *v1alpha1.Incident) (basis, string) {
	inv := inc.Status.Investigation
	svc, ok := configuredService(r.Config, inc)
	switch {
	case !ok:
		return basis{}, "the incident's service is not configured"
	case inv.Target == nil:
		return basis{}, "the investigation has no target"
	case inv.Target.Namespace != svc.Namespace || inv.Target.Deployment != svc.Deployment:
		return basis{}, "the investigation's target is not the service's configured target"
	case inv.Window == nil:
		return basis{}, "the investigation has no window; it was written by an earlier version"
	}
	w := evidence.Window{Start: inv.Window.Start.Time, End: inv.Window.End.Time}
	switch {
	case w.Start.After(w.End):
		return basis{}, "the investigation's window ends before it starts"
	case w.End.Sub(w.Start) > maxWindow:
		return basis{}, fmt.Sprintf("the investigation's window is longer than %s", maxWindow)
	case w.End.After(r.Now()):
		return basis{}, "the investigation's window ends in the future"
	case inv.CatalogRevision != r.Knowledge.Catalog.Revision():
		return basis{}, fmt.Sprintf("the investigation was read with catalogue %s, the loaded one is %s",
			inv.CatalogRevision, r.Knowledge.Catalog.Revision())
	}
	stored, err := evidenceOf(inv)
	if err != nil {
		return basis{}, err.Error()
	}
	b := basis{
		stored: stored,
		target: evidence.Target{Namespace: svc.Namespace, Service: svc.Name, Deployment: svc.Deployment},
		window: w,
	}
	if agent := r.agent(); agent != nil {
		in, err := AgentBasis(inc, r.Knowledge, agent.Logs)
		if err != nil {
			return basis{}, err.Error()
		}
		b.agent = &in
	}
	return b, ""
}

// write patches adv into status.investigation.advice of inc, which the
// caller has just read and found to hold the investigation adv is of, and
// reads it back. The patch carries inc's resource version: if the Incident
// changed since that read, by a re-investigation or anything else, the API
// server refuses it, and the kept assessment is checked and written again
// shortly. replaced reports that the investigation was replaced right after
// the write, taking the assessment with it; the new one is not assessed yet.
func (r *AdviceReconciler) write(ctx context.Context, key types.NamespacedName, inc *v1alpha1.Incident, adv *v1alpha1.Advice) (res ctrl.Result, replaced bool, err error) {
	base := inc.DeepCopy()
	was := runOf(inc.Status.Investigation)
	inc.Status.Investigation.Advice = adv
	if err := r.Client.Status().Patch(ctx, inc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			r.forget(key)
			return ctrl.Result{}, false, nil
		case apierrors.IsConflict(err):
			return ctrl.Result{RequeueAfter: conflictRetry}, false, nil
		case adv.Mode == v1alpha1.AdviceModeAgent && len(adv.Reads) > v1alpha1.MaxAdviceReads && refusesReads(err):
			// The CRD from before the agent takes MaxAdviceReads reads and
			// refuses the write as a whole. The assessment stays kept and is
			// stored once the CRD has been replaced.
			return ctrl.Result{}, false, fmt.Errorf("%s holds the agent's %d reads and was refused (%s): %w",
				adviceReadsField, len(adv.Reads), err.Error(), ErrOldCRD)
		}
		return ctrl.Result{}, false, fmt.Errorf("write advice: %w", err)
	}
	// A CRD from before status.investigation.advice existed makes the API
	// server prune the field: the patch succeeds and stores nothing. The
	// result stays kept, so the model is not asked again.
	if r.reader != nil {
		var stored v1alpha1.Incident
		if err := r.reader.Get(ctx, key, &stored); err != nil {
			if apierrors.IsNotFound(err) {
				r.forget(key)
				return ctrl.Result{}, false, nil
			}
			return ctrl.Result{}, false, fmt.Errorf("read back advice: %w", err)
		}
		got := stored.Status.Investigation
		// A re-investigation since the write replaced the investigation and
		// the advice with it: that is not a CRD pruning the field.
		if got != nil && !runOf(got).is(was) {
			r.dropReplaced(ctx, key, was, got)
			return ctrl.Result{}, true, nil
		}
		// A CRD from before the agent keeps the advice and prunes its mode:
		// what is stored would read as a two-step assessment.
		if got == nil || got.Advice == nil || got.Advice.Mode != adv.Mode {
			return ctrl.Result{}, false, ErrOldCRD
		}
	}
	r.forget(key)
	r.Metrics.adviceWritten(adv)
	ctrl.LoggerFrom(ctx).Info("advice written", "state", adv.State, "mode", adv.Mode, "rounds", adv.Rounds,
		"reads", len(adv.Reads), "hypotheses", len(adv.Hypotheses), "dropped", adv.Dropped)
	return ctrl.Result{}, false, nil
}

// adviceReadsField is the field whose limit grew with the agent, as the API
// server names it when it refuses a write.
const adviceReadsField = "status.investigation.advice.reads"

// refusesReads reports whether err is the API server refusing a write as
// invalid because of adviceReadsField: the installed CRD takes fewer reads.
func refusesReads(err error) bool {
	var status apierrors.APIStatus
	if !apierrors.IsInvalid(err) || !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	for _, cause := range status.Status().Details.Causes {
		if cause.Field == adviceReadsField {
			return true
		}
	}
	return false
}

// assess makes the playbook's read, asks the model which reads to add, makes
// them, and asks for hypotheses; with the agent configured it assesses in
// rounds instead. It always returns a result with a state.
func (r *AdviceReconciler) assess(ctx context.Context, inc *v1alpha1.Incident, b basis) *v1alpha1.Advice {
	if agent := r.agent(); agent != nil && b.agent != nil {
		return r.assessInRounds(ctx, inc, b, agent)
	}
	log := ctrl.LoggerFrom(ctx)
	inv := inc.Status.Investigation
	cat := r.Knowledge.Catalog
	stored, target, w := b.stored, b.target, b.window

	adv := &v1alpha1.Advice{Model: r.Advisor.Model, PromptRevision: advisor.PromptRevision(), StartedAt: metav1.NewTime(r.Now())}
	finish := func(state v1alpha1.AdviceState, class string) *v1alpha1.Advice {
		adv.State, adv.ErrorClass, adv.CompletedAt = state, class, metav1.NewTime(r.Now())
		return adv
	}
	all := stored
	read := map[string]bool{}
	for _, e := range stored {
		read[e.QueryID] = true
	}
	down := map[string]string{} // source → class of the failure that took it out of this assessment
	collectOne := func(ctx context.Context, q evidence.Query, by string) {
		ev := collect(ctx, r.Sources, r.queryTimeout, q, target, w, down)
		ev.ID = advisor.NextID(all)
		all = append(all, ev)
		read[q.ID] = true
		rec := record(ev)
		rec.RequestedBy = by
		adv.Reads = append(adv.Reads, rec)
	}

	// The read the decision points at, whatever the model does.
	in := advisor.Input{
		Alert: advisor.Alert{
			Name: kube.Printable(inc.Spec.AlertName), Service: kube.Printable(inc.Spec.Service),
			Environment: kube.Printable(inc.Spec.Environment),
		},
		Decision: advisor.DecisionLine("", ""),
		Describe: func(id string) string { return brief.Describe(cat, id) },
		MaxReads: maxModelReads,
	}
	if d := inv.Decision; d != nil {
		id := d.QueryID
		if d.Kind == "action" {
			id = d.ActionID
		}
		in.Decision = advisor.DecisionLine(d.Kind, id)
		in.Hypothesis = d.Hypothesis
		if q, ok := cat.Query(d.QueryID); ok && d.Kind == "query" && !read[q.ID] {
			collectOne(ctx, q, v1alpha1.RequestedByPlaybook)
		}
	}
	if inv.Outcome == v1alpha1.OutcomeNoProcedure {
		in.MaxReads = maxModelReadsNoProcedure
	}

	budget, cancel := context.WithTimeout(ctx, r.Budget)
	defer cancel()

	for _, q := range cat.Queries() {
		if !read[q.ID] && len(in.Unread) < maxUnread {
			in.Unread = append(in.Unread, q)
		}
	}
	if len(in.Unread) > 0 {
		in.Evidence = all
		step, cancelStep := context.WithTimeout(budget, r.Budget/3)
		began := time.Now()
		ids, err := r.model.ChooseReads(step, in)
		cancelStep()
		r.Metrics.modelCalled(advisor.StepReads, time.Since(began))
		if err != nil {
			log.Info("model call failed", "step", advisor.StepReads, "class", err.Class, "detail", err.Detail)
			return finish(v1alpha1.AdviceFailed, err.Class)
		}
		for _, id := range ids {
			if q, ok := cat.Query(id); ok { // CheckReads accepted only offered IDs
				collectOne(budget, q, v1alpha1.RequestedByModel)
			}
		}
	}

	available := false
	for _, e := range all {
		available = available || e.State == evidence.StateAvailable
	}
	if !available {
		return finish(v1alpha1.AdviceNoEvidence, "")
	}
	in.Evidence, in.Unread = all, nil
	began := time.Now()
	kept, dropped, err := r.model.Explain(budget, in)
	r.Metrics.modelCalled(advisor.StepHypotheses, time.Since(began))
	if err != nil {
		log.Info("model call failed", "step", advisor.StepHypotheses, "class", err.Class, "detail", err.Detail)
		return finish(v1alpha1.AdviceFailed, err.Class)
	}
	adv.Dropped = int32(dropped)
	for _, h := range kept {
		adv.Hypotheses = append(adv.Hypotheses, v1alpha1.AdviceHypothesis{Text: h.Text, Evidence: h.Evidence})
	}
	if len(adv.Hypotheses) == 0 {
		return finish(v1alpha1.AdviceRejected, "")
	}
	return finish(v1alpha1.AdviceComplete, "")
}

// keptFor returns the assessment kept for key if it belongs to the same
// Incident; one kept for an earlier Incident of that name is dropped.
func (r *AdviceReconciler) keptFor(key types.NamespacedName, uid types.UID) (keptAdvice, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.kept[key]
	if !ok {
		return keptAdvice{}, false
	}
	if k.uid != uid {
		delete(r.kept, key)
		return keptAdvice{}, false
	}
	return k, true
}

func (r *AdviceReconciler) keep(key types.NamespacedName, k keptAdvice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kept[key] = k
}

// drop discards the assessment kept for key and nothing else.
func (r *AdviceReconciler) drop(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.kept, key)
}

// hasKept reports whether an assessment is kept for key, of whichever
// Incident of that name.
func (r *AdviceReconciler) hasKept(key types.NamespacedName) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.kept[key]
	return ok
}

// note records that the investigation which of key cannot be assessed and
// reports whether that is news.
func (r *AdviceReconciler) note(key types.NamespacedName, which assessed) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if known, ok := r.unusable[key]; ok && known.is(which) {
		return false
	}
	r.unusable[key] = which
	return true
}

// noted reports whether the investigation which of key is known not to be
// assessable.
func (r *AdviceReconciler) noted(key types.NamespacedName, which assessed) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	known, ok := r.unusable[key]
	return ok && known.is(which)
}

// forget drops what is held for key: its Incident is gone or advised.
func (r *AdviceReconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.kept, key)
	delete(r.unusable, key)
}
