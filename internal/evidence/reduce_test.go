package evidence

import (
	"context"
	"math"
	"testing"
	"time"
)

func TestReduce(t *testing.T) {
	end := ts(t, "2026-01-15T10:00:00Z")
	at := func(secBefore int, v float64) Sample {
		return Sample{T: end.Add(-time.Duration(secBefore) * time.Second), V: v}
	}
	three := []Sample{at(60, 5), at(40, 1), at(20, 3)}
	cases := []struct {
		name      string
		q         Query
		in        []Sample
		state     State
		value     float64
		observed  time.Time
		nonFinite bool
	}{
		{"first", Query{Aggregate: "first", MaxAge: DefaultMaxAge}, three, StateAvailable, 5, three[0].T, false},
		{"last", Query{Aggregate: "last", MaxAge: DefaultMaxAge}, three, StateAvailable, 3, three[2].T, false},
		{"min", Query{Aggregate: "min", MaxAge: DefaultMaxAge}, three, StateAvailable, 1, three[1].T, false},
		{"max", Query{Aggregate: "max", MaxAge: DefaultMaxAge}, three, StateAvailable, 5, three[0].T, false},
		{"avg", Query{Aggregate: "avg", MaxAge: DefaultMaxAge}, three, StateAvailable, 3, three[2].T, false},
		{"empty", Query{Aggregate: "last", MaxAge: DefaultMaxAge}, nil, StateMissing, 0, time.Time{}, false},
		{"stale last", Query{Aggregate: "last", MaxAge: DefaultMaxAge}, []Sample{at(900, 7)}, StateMissing, 0, time.Time{}, false},
		{"stale first stays available", Query{Aggregate: "first", MaxAge: DefaultMaxAge}, []Sample{at(900, 7)}, StateAvailable, 7, at(900, 7).T, false},
		{"custom maxAge fresh", Query{Aggregate: "last", MaxAge: 30 * time.Second}, []Sample{at(30, 2)}, StateAvailable, 2, at(30, 2).T, false},
		{"custom maxAge stale", Query{Aggregate: "last", MaxAge: 30 * time.Second}, []Sample{at(31, 2)}, StateMissing, 0, time.Time{}, false},
		{"NaN", Query{Aggregate: "last", MaxAge: DefaultMaxAge}, []Sample{at(20, 1), at(10, math.NaN())}, StateError, 0, time.Time{}, true},
		{"+Inf", Query{Aggregate: "max", MaxAge: DefaultMaxAge}, []Sample{at(20, math.Inf(1))}, StateError, 0, time.Time{}, true},
		{"-Inf", Query{Aggregate: "min", MaxAge: DefaultMaxAge}, []Sample{at(20, math.Inf(-1))}, StateError, 0, time.Time{}, true},
		// A quiet minute makes a rate-based quantile NaN; for last and first
		// only the sample the value comes from decides.
		{"last: NaN earlier in the window", Query{Aggregate: "last", MaxAge: DefaultMaxAge}, []Sample{at(40, math.NaN()), at(20, 4)}, StateAvailable, 4, at(20, 4).T, false},
		{"first: NaN later in the window", Query{Aggregate: "first", MaxAge: DefaultMaxAge}, []Sample{at(40, 6), at(20, math.NaN())}, StateAvailable, 6, at(40, 6).T, false},
		{"first: NaN first sample", Query{Aggregate: "first", MaxAge: DefaultMaxAge}, []Sample{at(40, math.NaN()), at(20, 6)}, StateError, 0, time.Time{}, true},
		{"avg: NaN earlier in the window", Query{Aggregate: "avg", MaxAge: DefaultMaxAge}, []Sample{at(40, math.NaN()), at(20, 4)}, StateError, 0, time.Time{}, true},
		{"max: +Inf earlier in the window", Query{Aggregate: "max", MaxAge: DefaultMaxAge}, []Sample{at(40, math.Inf(1)), at(20, 4)}, StateError, 0, time.Time{}, true},
		{"min: NaN earlier in the window", Query{Aggregate: "min", MaxAge: DefaultMaxAge}, []Sample{at(40, math.NaN()), at(20, 4)}, StateError, 0, time.Time{}, true},
		// Freshness is judged first; a non-finite newest sample still counts.
		{"stale series ending in NaN is missing", Query{Aggregate: "last", MaxAge: DefaultMaxAge}, []Sample{at(900, math.NaN())}, StateMissing, 0, time.Time{}, false},
		{"fresh NaN newest sample is not missing", Query{Aggregate: "last", MaxAge: DefaultMaxAge}, []Sample{at(900, 1), at(10, math.NaN())}, StateError, 0, time.Time{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, v, obs, nf := Reduce(tc.q, tc.in, end)
			if state != tc.state || v != tc.value || !obs.Equal(tc.observed) || nf != tc.nonFinite {
				t.Errorf("Reduce = (%q, %v, %v, %v), want (%q, %v, %v, %v)", state, v, obs, nf, tc.state, tc.value, tc.observed, tc.nonFinite)
			}
		})
	}
}

func TestDisabledSource(t *testing.T) {
	w := window(t)
	q := Query{ID: "queue.depth", Unit: "messages"}
	var src LiveSource = DisabledSource{Name: SourcePrometheus}
	e := src.Collect(context.Background(), q, Target{}, w)
	if e.State != StateError || e.ErrorClass != ClassSourceDisabled || e.ID != "" ||
		e.Source != SourcePrometheus || e.QueryID != "queue.depth" || e.Unit != "messages" ||
		!e.Start.Equal(w.Start) || !e.End.Equal(w.End) || e.Detail == "" {
		t.Errorf("DisabledSource.Collect = %+v", e)
	}
}
