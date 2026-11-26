package evidence

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/meal/olorin/internal/yamlfile"
)

type sample struct {
	t time.Time
	v float64
}

type series struct {
	err     string
	samples []sample // sorted by time
}

// MaxSampleAge is how old the newest sample may be, relative to the end of
// the window, for a measurement to count as the current state. An older
// series is reported as missing rather than passed off as current.
const MaxSampleAge = 2 * time.Minute

// FixtureSource answers catalogue queries from a recorded measurements file.
type FixtureSource struct {
	linkBase string
	cat      *Catalog
	series   map[string]series
}

// NewFixtureSource loads measurementsPath. linkBase is the path shown in
// evidence links, normally the file's path relative to the repository root.
func NewFixtureSource(measurementsPath, linkBase string, cat *Catalog) (*FixtureSource, error) {
	var doc struct {
		Series []struct {
			QueryID string `yaml:"queryID"`
			Error   string `yaml:"error"`
			Samples []struct {
				T string   `yaml:"t"`
				V *float64 `yaml:"v"`
			} `yaml:"samples"`
		} `yaml:"series"`
	}
	if err := yamlfile.Load(measurementsPath, &doc); err != nil {
		return nil, err
	}
	s := &FixtureSource{linkBase: linkBase, cat: cat, series: make(map[string]series, len(doc.Series))}
	for _, raw := range doc.Series {
		if raw.QueryID == "" {
			return nil, fmt.Errorf("%s: series without queryID", measurementsPath)
		}
		if _, dup := s.series[raw.QueryID]; dup {
			return nil, fmt.Errorf("%s: duplicate series %q", measurementsPath, raw.QueryID)
		}
		sr := series{err: raw.Error}
		for _, rs := range raw.Samples {
			t, err := time.Parse(time.RFC3339, rs.T)
			if err != nil {
				return nil, fmt.Errorf("%s: series %q: %w", measurementsPath, raw.QueryID, err)
			}
			if rs.V == nil {
				// A sample without a value must never be read as zero.
				return nil, fmt.Errorf("%s: series %q: sample at %s has no value", measurementsPath, raw.QueryID, rs.T)
			}
			sr.samples = append(sr.samples, sample{t: t, v: *rs.V})
		}
		sort.SliceStable(sr.samples, func(i, j int) bool { return sr.samples[i].t.Before(sr.samples[j].t) })
		s.series[raw.QueryID] = sr
	}
	return s, nil
}

// Collect returns one Evidence per query ID, in order, with IDs E1..En.
// Samples outside [w.Start, w.End] are ignored, so data from after the
// evaluation time never reaches the caller. An unknown query ID is an error.
func (s *FixtureSource) Collect(queryIDs []string, w Window) ([]Evidence, error) {
	out := make([]Evidence, 0, len(queryIDs))
	for i, id := range queryIDs {
		q, ok := s.cat.Query(id)
		if !ok {
			return nil, fmt.Errorf("query %q is not in the catalogue", id)
		}
		e := Evidence{
			ID:      fmt.Sprintf("E%d", i+1),
			Source:  "fixture",
			QueryID: id,
			Start:   w.Start,
			End:     w.End,
			Unit:    q.Unit,
			State:   StateMissing,
			Link:    s.linkBase + "#" + q.Series,
		}
		sr := s.series[q.Series]
		var in []sample
		for _, sm := range sr.samples {
			if !sm.t.Before(w.Start) && !sm.t.After(w.End) {
				in = append(in, sm)
			}
		}
		switch {
		case sr.err != "":
			e.State = StateError
			e.Detail = sr.err
		case !finite(in):
			// NaN and ±Inf are not measurements a condition may be checked against.
			e.State = StateError
			e.Detail = "non-finite sample value"
		case len(in) == 0:
			// stays missing
		case q.Aggregate != "first" && w.End.Sub(in[len(in)-1].t) > MaxSampleAge:
			// The series stopped reporting; its last value is not the current state.
		default:
			e.State = StateAvailable
			e.Value, e.ObservedAt = aggregate(q.Aggregate, in)
		}
		out = append(out, e)
	}
	return out, nil
}

func finite(in []sample) bool {
	for _, sm := range in {
		if math.IsNaN(sm.v) || math.IsInf(sm.v, 0) {
			return false
		}
	}
	return true
}

// aggregate reduces time-ordered samples to one value and the timestamp of
// the last sample that contributed to it.
func aggregate(kind string, in []sample) (float64, time.Time) {
	last := in[len(in)-1]
	switch kind {
	case "first":
		return in[0].v, in[0].t
	case "min", "max":
		best := in[0]
		for _, sm := range in[1:] {
			if (kind == "min" && sm.v < best.v) || (kind == "max" && sm.v > best.v) {
				best = sm
			}
		}
		return best.v, best.t
	case "avg":
		sum := 0.0
		for _, sm := range in {
			sum += sm.v
		}
		return sum / float64(len(in)), last.t
	default: // "last"; LoadCatalog rejects anything else
		return last.v, last.t
	}
}
