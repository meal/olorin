package investigate

import (
	"context"
	"maps"
	"strconv"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/collect/logs"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/triage"
)

// readTriage makes the built-in reads of the target workload, in the order of
// triage.Queries, and stores them in inv as T1… with the findings that
// follow from them. It reads through collect like the playbook's evidence:
// inside the run's deadline and with the run's down map, so a source that
// failed for the playbook is not asked again. The incident store is one more
// source, for this Incident only; without r.Incidents its reads are
// source_disabled. It returns the records, for the decision whether logs are
// worth reading. Outcome, evidence and decision are not its business.
func (r *Reconciler) readTriage(ctx context.Context, inc *v1alpha1.Incident, inv *v1alpha1.Investigation,
	t evidence.Target, w evidence.Window, down map[string]string) []evidence.Evidence {
	// A copy: investigations run side by side and share r.Sources.
	sources := make(map[string]evidence.LiveSource, len(r.Sources)+1)
	maps.Copy(sources, r.Sources)
	delete(sources, evidence.SourceOlorin)
	if r.Incidents != nil {
		if own := r.Incidents(inc); own != nil {
			sources[evidence.SourceOlorin] = own
		}
	}

	queries := triage.Queries()
	records := make([]evidence.Evidence, 0, len(queries))
	inv.Triage = &v1alpha1.Triage{}
	for i, q := range queries {
		ev := collect(ctx, sources, r.queryTimeout, q, t, w, down)
		ev.ID = triage.ID(i)
		records = append(records, ev)
		inv.Triage.Records = append(inv.Triage.Records, record(ev))
	}
	for _, f := range triage.Findings(records) {
		inv.Triage.Findings = append(inv.Triage.Findings, v1alpha1.Finding{Kind: f.Kind, Evidence: f.Evidence})
	}
	return records
}

// readLogs stores the excerpts of the target's container logs in inv.Triage. They
// are read only with triage.logs configured, with a reader, when the triage
// records show trouble (triage.WantsLogs) and while the run's deadline has
// not passed. The text of a failed read goes to the operator's log only.
func (r *Reconciler) readLogs(ctx context.Context, inv *v1alpha1.Investigation, records []evidence.Evidence, t evidence.Target) {
	if r.Config.Triage == nil || r.Config.Triage.Logs == nil || r.Logs == nil || inv.Triage == nil ||
		!triage.WantsLogs(records) || expired(ctx) {
		return
	}
	excerpts := r.Logs(ctx, t)
	log := ctrl.LoggerFrom(ctx)
	for _, e := range excerpts {
		if e.State == evidence.StateError {
			log.Info("log read failed", "id", e.ID, "pod", e.Pod, "container", e.Container, "class", e.ErrorClass, "detail", e.Detail)
		}
	}
	inv.Triage.Logs = storedLogs(excerpts)
}

// storedLogs is the stored form of log excerpts: IDs L1, L2 by position,
// states, classes, counts and patterns, never the error text. logs.Source
// already keeps its limits; they are applied again here because a field the
// CRD refuses would fail the whole status write, on every retry. An excerpt
// in a state the CRD does not know is left out, and so is a pattern that
// counts no line. Only an available excerpt keeps lines and patterns.
func storedLogs(excerpts []logs.Excerpt) []v1alpha1.LogExcerpt {
	var out []v1alpha1.LogExcerpt
	for _, e := range excerpts {
		if len(out) == v1alpha1.MaxLogExcerpts {
			break
		}
		switch e.State {
		case evidence.StateAvailable, evidence.StateMissing, evidence.StateError:
		default:
			continue
		}
		s := v1alpha1.LogExcerpt{
			ID:  "L" + strconv.Itoa(len(out)+1),
			Pod: cutBytes(e.Pod, maxPodName), Container: cutBytes(e.Container, maxContainerName),
			Previous: e.Previous, State: string(e.State),
		}
		switch e.State {
		case evidence.StateError:
			s.ErrorClass = e.ErrorClass
		case evidence.StateAvailable:
			s.Lines, s.Truncated = storedCount(e.Lines), e.Truncated
			for _, p := range e.Patterns {
				if len(s.Patterns) == v1alpha1.MaxLogPatterns {
					break
				}
				if p.Count < 1 {
					continue
				}
				s.Patterns = append(s.Patterns, v1alpha1.LogPattern{
					Count: storedCount(p.Count), Sample: cutBytes(kube.Printable(p.Sample), v1alpha1.MaxLogSample),
				})
			}
		}
		out = append(out, s)
	}
	return out
}

// The longest pod and container names the CRD stores: those of Kubernetes.
const (
	maxPodName       = 253
	maxContainerName = 63
)

// cutBytes shortens s to at most limit bytes without splitting a character.
func cutBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	n := 0
	for i := range s { // i is the start of each character
		if i > limit {
			break
		}
		n = i
	}
	return s[:n]
}

// storedCount is n as the CRD stores a count: not negative, within int32.
func storedCount(n int) int32 {
	const most = 1<<31 - 1
	return int32(min(max(n, 0), most)) //nolint:gosec // bounded just here
}
