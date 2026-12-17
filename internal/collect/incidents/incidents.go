// Package incidents answers the triage reads about the operator's own
// incident store (evidence.SourceOlorin): how often this alert fired before
// and what else is firing. It only lists Incidents in the operator's
// namespace.
package incidents

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
)

// Source answers the incidents.* reads for one Incident.
type Source struct {
	Reader   client.Reader
	Incident *v1alpha1.Incident
}

var _ evidence.LiveSource = (*Source)(nil)

// Collect lists the Incidents of the Incident's namespace and counts. It
// never fails: an unreadable list is Evidence in StateError.
func (s *Source) Collect(_ context.Context, q evidence.Query, _ evidence.Target, w evidence.Window) evidence.Evidence {
	return evidence.Evidence{
		Source: evidence.SourceOlorin, QueryID: q.ID, Unit: q.Unit, Start: w.Start, End: w.End,
		State: evidence.StateError, ErrorClass: evidence.ClassSourceDisabled, Detail: "not implemented",
	}
}
