package investigate

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/collect/logs"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

const (
	// maxConcurrent is how many investigations run at once.
	maxConcurrent = 4
	// defaultDeadline bounds one investigation, queries and event list included.
	defaultDeadline = 30 * time.Second
	// defaultQueryTimeout bounds one query.
	defaultQueryTimeout = 5 * time.Second
	// lookBack is how long before the alert started the window opens.
	lookBack = 15 * time.Minute
	// maxWindow is the longest window read.
	maxWindow = time.Hour
	// conflictRetry is how soon a re-run is made again after its write met
	// a newer Incident.
	conflictRetry = 200 * time.Millisecond
)

// ErrOldCRD means the API server dropped status.investigation from a
// successful write: its Incident CRD predates the field.
var ErrOldCRD = errors.New("status.investigation was not stored: the installed Incident CRD is older than this operator; " +
	"apply the current one with `kubectl apply --server-side -f charts/olorin/crds/`")

// Reconciler investigates each firing Incident once, and again when its
// reinvestigate annotation asks for it, and patches the result into
// status.investigation, touching no other status field.
type Reconciler struct {
	Client    client.Client
	Config    *config.Config
	Knowledge *Knowledge
	// Sources answer catalogue queries, keyed by evidence.SourcePrometheus and
	// evidence.SourceKubernetes. A source without an entry is disabled.
	Sources map[string]evidence.LiveSource
	// Timeline lists events about the target; nil leaves the timeline empty.
	Timeline func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error)
	// Incidents returns the source of the operator's own incident store
	// (evidence.SourceOlorin) for one Incident; triage asks it how often the
	// alert fired before and what else is firing. nil → those reads are
	// source_disabled.
	Incidents func(*v1alpha1.Incident) evidence.LiveSource
	// Logs reads the log excerpts of the target's containers. It is called
	// only with triage.logs configured and when the triage records show
	// trouble; nil → no excerpts.
	Logs     func(context.Context, evidence.Target) []logs.Excerpt
	Now      func() time.Time
	Deadline time.Duration // 0 → 30s
	Metrics  *Metrics      // nil → unregistered metrics

	// reader reads around the cache, which may not show this controller's
	// own latest write yet.
	reader client.Reader
	// queryTimeout bounds one query within the run deadline; 0 → 5s.
	queryTimeout time.Duration

	// refused holds, per Incident, the reinvestigate value that was last
	// refused, so that it is logged and counted once.
	mu      sync.Mutex
	refused map[types.NamespacedName]refusedRequest
}

// SetupWithManager runs the controller on Incident creates (a restart replays
// one for every stored Incident), spec changes and annotation changes: a
// re-investigation is asked for with an annotation. Status writes, its own
// included, do not trigger it.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Config == nil || r.Knowledge == nil {
		return errors.New("investigation controller needs configuration and knowledge")
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Metrics == nil {
		r.Metrics = NewMetrics(prometheus.NewRegistry())
	}
	r.reader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		Named("investigation").
		For(&v1alpha1.Incident{}, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrent}).
		Complete(r)
}

// Reconcile investigates one Incident if nextStep says so. The result is
// written once, at the end; if the write fails the whole run is retried with
// backoff, which is safe because reads have no side effects.
//
// A re-run replaces status.investigation as a whole, the assessment and
// triage of the run before included. Its write carries the resourceVersion
// it read: the patch only removes what that copy held, so an assessment
// stored while the re-run was reading would otherwise survive into the new
// investigation. A conflict makes the run again from the newer Incident.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	key := req.NamespacedName
	var inc v1alpha1.Incident
	if err := r.Client.Get(ctx, key, &inc); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	next := nextStep(&inc)
	if !next.run && (next.refused == "" || r.wasRefused(key, inc.UID, inc.Annotations[v1alpha1.AnnotationReinvestigate])) {
		return ctrl.Result{}, nil
	}
	// An event during a run queues another reconcile that may read the cache
	// before it shows the result just written; confirm on the server.
	if r.reader != nil {
		var fresh v1alpha1.Incident
		if err := r.reader.Get(ctx, key, &fresh); err != nil {
			if apierrors.IsNotFound(err) {
				r.forget(key)
			}
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		inc, next = fresh, nextStep(&fresh)
	}
	if !next.run {
		r.noteRefusal(ctx, key, &inc, next)
		return ctrl.Result{}, nil
	}

	began := time.Now()
	inv, n := r.investigate(ctx, &inc)
	inv.Request = next.request
	patch := client.MergeFrom(inc.DeepCopy())
	if next.rerun {
		inv.Run = int32(RunOf(inc.Status.Investigation) + 1) //nolint:gosec // nextStep keeps it under MaxInvestigationRuns
		patch = client.MergeFromWithOptions(inc.DeepCopy(), client.MergeFromWithOptimisticLock{})
		n.rerun = true
	}
	inc.Status.Investigation = inv
	if err := r.Client.Status().Patch(ctx, &inc, patch); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			r.forget(key)
			return ctrl.Result{}, nil
		case next.rerun && apierrors.IsConflict(err):
			ctrl.LoggerFrom(ctx).V(1).Info("the incident changed during the re-run; running again")
			return ctrl.Result{RequeueAfter: conflictRetry}, nil
		}
		return ctrl.Result{}, fmt.Errorf("write investigation: %w", err)
	}
	// A CRD from before status.investigation existed makes the API server
	// prune the field: the patch succeeds and stores nothing. A CRD from
	// before triage or re-investigation prunes those fields alone.
	if r.reader != nil {
		var stored v1alpha1.Incident
		if err := r.reader.Get(ctx, key, &stored); err != nil {
			if err := client.IgnoreNotFound(err); err != nil {
				return ctrl.Result{}, fmt.Errorf("read back investigation: %w", err)
			}
			return ctrl.Result{}, nil
		}
		if stored.Status.Investigation == nil {
			return ctrl.Result{}, ErrOldCRD
		}
		if field := prunedField(inv, stored.Status.Investigation); field != "" {
			return ctrl.Result{}, fmt.Errorf("status.investigation.%s was dropped: %w", field, ErrOldCRD)
		}
	}
	r.Metrics.written(inv, n, time.Since(began))
	ctrl.LoggerFrom(ctx).Info("investigation written", "outcome", inv.Outcome, "run", RunOf(inv))
	// A first investigation is made whatever the annotation holds.
	r.noteRefusal(ctx, key, &inc, next)
	return ctrl.Result{}, nil
}

// noteRefusal logs and counts, once per Incident and value, a reinvestigate
// annotation that is not honoured. The value itself is logged only when it
// is a token: anything else is text from whoever may annotate the Incident.
func (r *Reconciler) noteRefusal(ctx context.Context, key types.NamespacedName, inc *v1alpha1.Incident, next runStep) {
	asked := inc.Annotations[v1alpha1.AnnotationReinvestigate]
	if next.refused == "" || !r.refuse(key, inc.UID, asked) {
		return
	}
	r.Metrics.rerunRefused(next.refused)
	log := ctrl.LoggerFrom(ctx)
	switch next.refused {
	case rerunLimit:
		log.Info("no re-investigation: the incident has had all its investigations",
			"request", asked, "runs", RunOf(inc.Status.Investigation), "limit", v1alpha1.MaxInvestigationRuns)
	default:
		log.Info("no re-investigation: the value of "+v1alpha1.AnnotationReinvestigate+
			" is not a token of printable ASCII characters without spaces",
			"length", len(asked), "longest", v1alpha1.MaxRequestLength)
	}
}

// investigate builds the investigation of inc. Nothing it reads is written.
func (r *Reconciler) investigate(ctx context.Context, inc *v1alpha1.Incident) (*v1alpha1.Investigation, notes) {
	log := ctrl.LoggerFrom(ctx)
	var n notes
	started := r.Now()
	deadline := r.Deadline
	if deadline <= 0 {
		deadline = defaultDeadline
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	inv := &v1alpha1.Investigation{StartedAt: metav1.NewTime(started)}
	finish := func(o v1alpha1.InvestigationOutcome) (*v1alpha1.Investigation, notes) {
		inv.Outcome, inv.CompletedAt = o, metav1.NewTime(r.Now())
		return inv, n
	}

	svc, ok := configuredService(r.Config, inc)
	if !ok {
		return finish(v1alpha1.OutcomeNoTarget)
	}
	target := evidence.Target{Namespace: svc.Namespace, Service: svc.Name, Deployment: svc.Deployment}
	inv.Target = &v1alpha1.InvestigationTarget{Namespace: target.Namespace, Deployment: target.Deployment}
	// With a known target the window and catalogue are stored even when no
	// playbook applies: the advice controller reads over them.
	w := Window(inc.Spec.StartsAt.Time, started)
	inv.Window = &v1alpha1.TimeWindow{Start: metav1.NewTime(w.Start), End: metav1.NewTime(w.End)}
	inv.CatalogRevision = r.Knowledge.Catalog.Revision()

	down := map[string]string{} // source → class of the failure that took it out of this run
	outcome := r.followPlaybook(ctx, inc, inv, target, w, down, &n)

	// Triage reads the workload whatever the playbook said, and never
	// changes what it said. The events come before the logs: they are the
	// older promise and the cheaper read.
	triaged := r.Config.Triage != nil
	var records []evidence.Evidence
	if triaged {
		records = r.readTriage(ctx, inc, inv, target, w, down)
	}
	if outcome != v1alpha1.OutcomeNoProcedure || triaged {
		var listErr error
		inv.Timeline, inv.TimelineState, listErr = r.timeline(ctx, target, w)
		n.eventsTruncated = inv.TimelineState == v1alpha1.TimelineTruncated
		if n.eventsFailed = listErr != nil; n.eventsFailed {
			log.Info("event list failed; the timeline is left empty", "namespace", target.Namespace, "error", listErr.Error())
		}
	}
	if triaged {
		r.readLogs(ctx, inv, records, target)
	}
	return finish(outcome)
}

// followPlaybook finds the playbook of inc, reads its evidence into inv as
// E1… and stores its decision. It returns the outcome: NoProcedure, with
// nothing read, when no playbook applies; else Complete, or Partial when a
// record is not available.
func (r *Reconciler) followPlaybook(ctx context.Context, inc *v1alpha1.Incident, inv *v1alpha1.Investigation,
	target evidence.Target, w evidence.Window, down map[string]string, n *notes) v1alpha1.InvestigationOutcome {
	log := ctrl.LoggerFrom(ctx)
	pb, err := playbook.Match(r.Knowledge.Playbooks, inc.Spec.AlertName, inc.Spec.Service)
	if err != nil {
		// Which procedure applies must never depend on file order: none does.
		log.Error(err, "several playbooks match; none is applied")
		n.notApplied = reasonAmbiguous
		return v1alpha1.OutcomeNoProcedure
	}
	if pb == nil {
		return v1alpha1.OutcomeNoProcedure
	}
	// Evidence is never collected from one workload to justify a change to another.
	if want := target.Namespace + "/" + target.Deployment; pb.Action.Target != want {
		log.Info("playbook not applied: its action target is not the service's configured target",
			"playbook", pb.ID, "actionTarget", pb.Action.Target, "configuredTarget", want)
		n.notApplied = reasonTargetMismatch
		return v1alpha1.OutcomeNoProcedure
	}

	inv.Playbook = &v1alpha1.PlaybookRef{ID: pb.ID, Version: int32(pb.Version), Revision: pb.Revision}

	evs := make([]evidence.Evidence, 0, len(pb.Evidence))
	outcome := v1alpha1.OutcomeComplete
	for i, id := range pb.Evidence {
		q, _ := r.Knowledge.Catalog.Query(id) // playbook.Load checked every ID
		ev := collect(ctx, r.Sources, r.queryTimeout, q, target, w, down)
		ev.ID = "E" + strconv.Itoa(i+1)
		if ev.State != evidence.StateAvailable {
			outcome = v1alpha1.OutcomePartial
		}
		evs = append(evs, ev)
		inv.Evidence = append(inv.Evidence, record(ev))
	}
	d := decisionRecord(playbook.Evaluate(pb, evs))
	inv.Decision = &d
	return outcome
}

// configuredService returns the configured target of the incident's service:
// the only target either controller reads. Without configuration there is
// none.
func configuredService(cfg *config.Config, inc *v1alpha1.Incident) (config.Service, bool) {
	if cfg == nil {
		return config.Service{}, false
	}
	src, ok := cfg.Source(inc.Spec.Source)
	if !ok {
		return config.Service{}, false
	}
	return src.Service(inc.Spec.Service)
}

// collect answers one query from sources, each read bounded by timeout (0 →
// 5s). A query not started before ctx's deadline is not sent. Once a source
// is unreachable or times out, down holds its class and its remaining
// queries in this run are not sent either. A query not sent is recorded as
// not_attempted. Both the investigation and the advice controller read
// through it.
func collect(ctx context.Context, sources map[string]evidence.LiveSource, timeout time.Duration,
	q evidence.Query, t evidence.Target, w evidence.Window, down map[string]string) evidence.Evidence {
	unsent := func(why string) evidence.Evidence {
		return evidence.Evidence{
			Source: q.Source, QueryID: q.ID, Unit: q.Unit, Start: w.Start, End: w.End,
			State: evidence.StateError, ErrorClass: evidence.ClassNotAttempted, Detail: why,
		}
	}
	if expired(ctx) {
		return unsent("the investigation's deadline had passed")
	}
	if class, ok := down[q.Source]; ok {
		return unsent("an earlier query to this source failed as " + class)
	}
	src, ok := sources[q.Source]
	if !ok || src == nil {
		src = evidence.DisabledSource{Name: q.Source}
	}
	if timeout <= 0 {
		timeout = defaultQueryTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ev := src.Collect(ctx, q, t, w)
	ev.Source, ev.QueryID = q.Source, q.ID
	if ev.State != evidence.StateError {
		return ev
	}
	// The error text is for the operator's log only; status keeps the class.
	ctrl.LoggerFrom(ctx).Info("evidence read failed",
		"queryID", q.ID, "source", q.Source, "class", ev.ErrorClass, "detail", ev.Detail)
	if ev.ErrorClass == evidence.ClassUnreachable || ev.ErrorClass == evidence.ClassTimeout {
		down[q.Source] = ev.ErrorClass
	}
	return ev
}

// expired reports whether ctx's deadline has passed. ctx.Err() turns
// non-nil only once the deadline's timer has fired; the clock decides first.
func expired(ctx context.Context) bool {
	dl, ok := ctx.Deadline()
	return ctx.Err() != nil || (ok && !time.Now().Before(dl))
}

// timeline lists the events about the target. A truncated list is stored as
// found. Any other failure leaves the timeline empty, Unavailable, and is
// returned. Past the run's deadline, or without an event lister, nothing is
// listed: the timeline is Unavailable and no failure is returned.
func (r *Reconciler) timeline(ctx context.Context, t evidence.Target, w evidence.Window) ([]v1alpha1.TimelineEvent, v1alpha1.TimelineState, error) {
	if r.Timeline == nil || expired(ctx) {
		return nil, v1alpha1.TimelineUnavailable, nil
	}
	state := v1alpha1.TimelineComplete
	events, err := r.Timeline(ctx, t, w)
	switch {
	case errors.Is(err, kube.ErrTruncated):
		state = v1alpha1.TimelineTruncated
	case err != nil:
		return nil, v1alpha1.TimelineUnavailable, err
	}
	var out []v1alpha1.TimelineEvent
	events = events[max(0, len(events)-v1alpha1.MaxTimelineEvents):]
	for _, e := range events {
		out = append(out, v1alpha1.TimelineEvent{
			Time: metav1.NewTime(e.Time), Type: e.Type, Object: e.Object, Reason: e.Reason, Message: e.Message,
		})
	}
	return out, state, nil
}

// record is the stored form of one measurement. Value (or Rows for a table)
// and ObservedAt are set only for available evidence; the error class only
// for an error.
func record(e evidence.Evidence) v1alpha1.EvidenceRecord {
	rec := v1alpha1.EvidenceRecord{ID: e.ID, QueryID: e.QueryID, Source: e.Source, State: string(e.State), Unit: e.Unit}
	switch e.State {
	case evidence.StateAvailable:
		if len(e.Rows) > 0 {
			for _, r := range e.Rows {
				rec.Rows = append(rec.Rows, v1alpha1.EvidenceRow{Label: r.Label, Value: formatNumber(r.Value)})
			}
			rec.Truncated = e.Truncated
		} else {
			rec.Value = formatNumber(e.Value)
		}
		if !e.ObservedAt.IsZero() {
			at := metav1.NewTime(e.ObservedAt)
			rec.ObservedAt = &at
		}
	case evidence.StateError:
		rec.ErrorClass = e.ErrorClass
	}
	return rec
}

// formatNumber is how a stored value is written; it parses back exactly.
func formatNumber(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// decisionRecord is the stored form of a decision; the hypothesis is cut to
// v1alpha1.MaxHypothesis characters.
func decisionRecord(d playbook.Decision) v1alpha1.DecisionRecord {
	rec := v1alpha1.DecisionRecord{
		Kind: string(d.Kind), ActionID: d.ActionID, QueryID: d.QueryID,
		Hypothesis: d.Hypothesis, Missing: d.Missing,
	}
	if runes := []rune(rec.Hypothesis); len(runes) > v1alpha1.MaxHypothesis {
		rec.Hypothesis = string(runes[:v1alpha1.MaxHypothesis])
	}
	if d.FailedCondition != nil {
		rec.FailedCondition = d.FailedCondition.Evidence
	}
	return rec
}

// Window is the time range an investigation reads: from 15 minutes before the
// alert started, but no more than an hour back, to now. Both ends are whole
// seconds, as Prometheus is asked and as status stores them.
func Window(startsAt, now time.Time) evidence.Window {
	now = now.Truncate(time.Second)
	start := startsAt.Truncate(time.Second).Add(-lookBack)
	if earliest := now.Add(-maxWindow); start.Before(earliest) {
		start = earliest
	}
	if start.After(now) {
		start = now
	}
	return evidence.Window{Start: start, End: now}
}
