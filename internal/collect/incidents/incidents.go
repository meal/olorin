// Package incidents answers the triage reads about the operator's own
// incident store (evidence.SourceOlorin): how often this alert fired before
// and what else is firing. It only lists Incidents in the operator's
// namespace.
package incidents

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
)

// link is the Link of every record of this source: the store has no address
// a person could open, so it names the store.
const link = "olorin:incidents"

// Source answers the incidents.* reads for one Incident.
type Source struct {
	Reader   client.Reader
	Incident *v1alpha1.Incident
	Now      func() time.Time // nil: time.Now
}

var _ evidence.LiveSource = (*Source)(nil)

func (s *Source) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Collect lists the Incidents of the Incident's namespace and counts. It
// never fails: an unreadable list is Evidence in StateError.
//
// A count of zero is available: the store was read and held nothing of the
// kind. The Incident itself is never counted. ObservedAt is the time of the
// read; the query's aggregate and the target do not apply.
func (s *Source) Collect(ctx context.Context, q evidence.Query, _ evidence.Target, w evidence.Window) evidence.Evidence {
	ev := evidence.Evidence{
		Source:  evidence.SourceOlorin,
		QueryID: q.ID,
		Unit:    q.Unit,
		Start:   w.Start,
		End:     w.End,
		Link:    link,
	}
	fail := func(class, detail string) evidence.Evidence {
		ev.State, ev.ErrorClass, ev.Detail = evidence.StateError, class, detail
		return ev
	}

	counts, ok := reads[q.Read]
	if !ok {
		return fail(evidence.ClassBadQuery, "unknown read "+strconv.Quote(q.Read))
	}
	switch {
	case s.Reader == nil || s.Incident == nil:
		return fail(evidence.ClassSourceDisabled, "the incident store source has no reader or no incident")
	case s.Incident.Namespace == "":
		// An empty namespace would list every namespace's Incidents.
		return fail(evidence.ClassSourceDisabled, "the incident has no namespace to list")
	}

	// No label selector: labels are mutable, the spec decides. No paging
	// either, so the count is of one consistent list.
	var list v1alpha1.IncidentList
	if err := s.Reader.List(ctx, &list, client.InNamespace(s.Incident.Namespace)); err != nil {
		return fail(errorClass(ctx, err), err.Error())
	}
	n := 0
	for i := range list.Items {
		other := &list.Items[i]
		// A name is one object of the namespace: this is the Incident
		// itself, whatever the copy in hand says about it.
		if other.Name == s.Incident.Name {
			continue
		}
		if counts(s.Incident, other) {
			n++
		}
	}
	ev.State, ev.Value, ev.ObservedAt = evidence.StateAvailable, float64(n), s.now()
	return ev
}

// reads maps a read to the rule that says whether another stored Incident
// counts for the one under investigation.
var reads = map[string]func(inc, other *v1alpha1.Incident) bool{
	// An earlier episode of this alert: same source, alert name and
	// service, started before this one, whatever became of it. An episode
	// with the same start is not earlier.
	evidence.ReadIncidentsEarlierEpisodes: func(inc, other *v1alpha1.Incident) bool {
		return other.Spec.Source == inc.Spec.Source &&
			other.Spec.AlertName == inc.Spec.AlertName &&
			other.Spec.Service == inc.Spec.Service &&
			other.Spec.StartsAt.Time.Before(inc.Spec.StartsAt.Time)
	},
	// Another alert firing in the same cluster and environment, from any
	// source: firing as the sender last said, not replaced by a later
	// episode, and not this alert series. An absent Superseded condition
	// counts as not superseded, as it does for the investigation.
	evidence.ReadIncidentsFiringElsewhere: func(inc, other *v1alpha1.Incident) bool {
		return other.Spec.Cluster == inc.Spec.Cluster &&
			other.Spec.Environment == inc.Spec.Environment &&
			other.Spec.State == v1alpha1.StateFiring &&
			!meta.IsStatusConditionTrue(other.Status.Conditions, v1alpha1.ConditionSuperseded) &&
			other.Spec.Fingerprint != inc.Spec.Fingerprint
	},
}

// errorClass maps a failed list to an error class, as the Kubernetes source
// does; the error text goes only to Evidence.Detail, for the log.
func errorClass(ctx context.Context, err error) string {
	var ne net.Error
	switch {
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return evidence.ClassForbidden
	case ctx.Err() != nil, errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		(errors.As(err, &ne) && ne.Timeout()):
		return evidence.ClassTimeout
	}
	return evidence.ClassUnreachable
}
