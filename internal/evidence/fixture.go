package evidence

import (
	"fmt"
	"sort"
	"time"

	"github.com/meal/olorin/internal/yamlfile"
)

type series struct {
	err     string
	samples []Sample // sorted by time
}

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
			sr.samples = append(sr.samples, Sample{T: t, V: *rs.V})
		}
		sort.SliceStable(sr.samples, func(i, j int) bool { return sr.samples[i].T.Before(sr.samples[j].T) })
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
		var in []Sample
		for _, sm := range sr.samples {
			if !sm.T.Before(w.Start) && !sm.T.After(w.End) {
				in = append(in, sm)
			}
		}
		if sr.err != "" {
			e.State = StateError
			e.Detail = sr.err
		} else if state, v, at, nonFinite := Reduce(q, in, w.End); nonFinite {
			// NaN and ±Inf are not measurements a condition may be checked against.
			e.State = StateError
			e.Detail = "non-finite sample value"
		} else {
			e.State, e.Value, e.ObservedAt = state, v, at
		}
		out = append(out, e)
	}
	return out, nil
}
