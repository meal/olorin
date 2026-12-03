package evidence

import (
	"math"
	"time"
)

// Sample is one timestamped measurement.
type Sample struct {
	T time.Time
	V float64
}

// Reduce applies q's aggregate to time-ordered samples that already lie inside
// the window ending at end. It returns StateMissing for no samples or (for
// aggregates other than "first") a last sample older than q.MaxAge; a
// non-finite newest sample still counts as a sample for that check.
// nonFinite reports a NaN or ±Inf among the samples the value is computed
// from, which the caller turns into an error: for "first" and "last" only the
// sample used, for "min", "max" and "avg" any sample in the window.
// observedAt is the time of the sample the value came from (the last sample
// for avg and last).
func Reduce(q Query, in []Sample, end time.Time) (state State, value float64, observedAt time.Time, nonFinite bool) {
	if len(in) == 0 {
		return StateMissing, 0, time.Time{}, false
	}
	first, last := in[0], in[len(in)-1]
	if q.Aggregate != "first" && end.Sub(last.T) > q.MaxAge {
		// The series stopped reporting; its last value is not the current state.
		return StateMissing, 0, time.Time{}, false
	}
	switch q.Aggregate {
	case "first":
		if !finite(first.V) {
			return StateError, 0, time.Time{}, true
		}
		return StateAvailable, first.V, first.T, false
	case "min", "max", "avg":
		for _, sm := range in {
			if !finite(sm.V) {
				return StateError, 0, time.Time{}, true
			}
		}
		if q.Aggregate == "avg" {
			sum := 0.0
			for _, sm := range in {
				sum += sm.V
			}
			return StateAvailable, sum / float64(len(in)), last.T, false
		}
		best := in[0]
		for _, sm := range in[1:] {
			if (q.Aggregate == "min" && sm.V < best.V) || (q.Aggregate == "max" && sm.V > best.V) {
				best = sm
			}
		}
		return StateAvailable, best.V, best.T, false
	default: // "last"; LoadCatalog rejects anything else
		if !finite(last.V) {
			return StateError, 0, time.Time{}, true
		}
		return StateAvailable, last.V, last.T, false
	}
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
