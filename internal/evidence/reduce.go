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
// aggregates other than "first") a last sample older than q.MaxAge; nonFinite
// reports a NaN or ±Inf sample, which the caller turns into an error.
// observedAt is the time of the sample the value came from (the last sample
// for avg and last).
func Reduce(q Query, in []Sample, end time.Time) (state State, value float64, observedAt time.Time, nonFinite bool) {
	for _, sm := range in {
		if math.IsNaN(sm.V) || math.IsInf(sm.V, 0) {
			return StateError, 0, time.Time{}, true
		}
	}
	if len(in) == 0 {
		return StateMissing, 0, time.Time{}, false
	}
	last := in[len(in)-1]
	if q.Aggregate != "first" && end.Sub(last.T) > q.MaxAge {
		// The series stopped reporting; its last value is not the current state.
		return StateMissing, 0, time.Time{}, false
	}
	switch q.Aggregate {
	case "first":
		return StateAvailable, in[0].V, in[0].T, false
	case "min", "max":
		best := in[0]
		for _, sm := range in[1:] {
			if (q.Aggregate == "min" && sm.V < best.V) || (q.Aggregate == "max" && sm.V > best.V) {
				best = sm
			}
		}
		return StateAvailable, best.V, best.T, false
	case "avg":
		sum := 0.0
		for _, sm := range in {
			sum += sm.V
		}
		return StateAvailable, sum / float64(len(in)), last.T, false
	default: // "last"; LoadCatalog rejects anything else
		return StateAvailable, last.V, last.T, false
	}
}
