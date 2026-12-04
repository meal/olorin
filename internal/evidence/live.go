package evidence

import "context"

// Target names what a live query is about. The values come from operator
// configuration, never from an alert.
type Target struct{ Namespace, Service, Deployment string }

// LiveSource reads one catalogue query from a running system.
type LiveSource interface {
	// Collect never fails: an unreadable source is Evidence in StateError
	// with ErrorClass set. ID is left empty; Source, QueryID, Unit, Start,
	// End and Link are filled.
	Collect(ctx context.Context, q Query, t Target, w Window) Evidence
}

// Error classes stored in Evidence.ErrorClass. Source error text is never kept.
const (
	ClassUnreachable    = "unreachable"
	ClassTimeout        = "timeout"
	ClassBadQuery       = "bad_query"
	ClassMultipleSeries = "multiple_series"
	ClassBadResponse    = "bad_response"
	ClassNotANumber     = "not_a_number"
	ClassSourceDisabled = "source_disabled"
	ClassForbidden      = "forbidden"
	// ClassNotAttempted marks a query that was never sent: its source had
	// already failed as unreachable or timed out in this run, or the run's
	// deadline had passed.
	ClassNotAttempted = "not_attempted"
)

// IsClass reports whether c is one of the error classes above.
func IsClass(c string) bool {
	switch c {
	case ClassUnreachable, ClassTimeout, ClassBadQuery, ClassMultipleSeries,
		ClassBadResponse, ClassNotANumber, ClassSourceDisabled, ClassForbidden, ClassNotAttempted:
		return true
	}
	return false
}

// DisabledSource stands in for a source the installation has not configured.
type DisabledSource struct{ Name string }

// Collect always reports ClassSourceDisabled.
func (d DisabledSource) Collect(_ context.Context, q Query, _ Target, w Window) Evidence {
	return Evidence{
		Source:     d.Name,
		QueryID:    q.ID,
		Unit:       q.Unit,
		Start:      w.Start,
		End:        w.End,
		State:      StateError,
		ErrorClass: ClassSourceDisabled,
		Detail:     "no address is configured for source " + d.Name,
	}
}
