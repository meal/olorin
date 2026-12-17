package investigate

import (
	"fmt"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/collect/logs"
	"github.com/meal/olorin/internal/evidence"
)

// TriageOf checks and converts the stored triage records of inv (IDs T…).
// Without triage it returns nil. A record from the operator's own incident
// store links to nothing.
func TriageOf(inv *v1alpha1.Investigation) ([]evidence.Evidence, error) {
	if inv == nil || inv.Triage == nil {
		return nil, nil
	}
	if n := len(inv.Triage.Records); n > v1alpha1.MaxTriageRecords {
		return nil, fmt.Errorf("stored triage has %d records, at most %d are stored", n, v1alpha1.MaxTriageRecords)
	}
	var own, rest []v1alpha1.EvidenceRecord
	for _, r := range inv.Triage.Records {
		if r.Source == evidence.SourceOlorin {
			// recordsOf knows the two external sources only; the record is
			// checked as a Kubernetes one and its source put back below.
			r.Source = evidence.SourceKubernetes
			own = append(own, r)
			continue
		}
		rest = append(rest, r)
	}
	converted, err := recordsOf(inv, append(rest, own...), false)
	if err != nil {
		return nil, fmt.Errorf("triage: %w", err)
	}
	byID := make(map[string]evidence.Evidence, len(converted))
	for i, e := range converted {
		if i >= len(rest) {
			e.Source, e.Link = evidence.SourceOlorin, "olorin:incidents"
		}
		byID[e.ID] = e
	}
	out := make([]evidence.Evidence, 0, len(converted))
	for _, r := range inv.Triage.Records { // stored order
		out = append(out, byID[r.ID])
	}
	return out, nil
}

// LogsOf converts the stored log excerpts of inv (IDs L…). Without any it
// returns nil.
func LogsOf(inv *v1alpha1.Investigation) []logs.Excerpt {
	if inv == nil || inv.Triage == nil {
		return nil
	}
	var out []logs.Excerpt
	for _, l := range inv.Triage.Logs {
		e := logs.Excerpt{
			ID: l.ID, Pod: l.Pod, Container: l.Container, Previous: l.Previous,
			State: evidence.State(l.State), ErrorClass: l.ErrorClass,
			Lines: int(l.Lines), Truncated: l.Truncated,
		}
		for _, p := range l.Patterns {
			e.Patterns = append(e.Patterns, logs.Pattern{Count: int(p.Count), Sample: p.Sample})
		}
		out = append(out, e)
	}
	return out
}

// RunOf is the number of the stored investigation: 1 for the first, whose
// record carries no number.
func RunOf(inv *v1alpha1.Investigation) int {
	if inv == nil || inv.Run < 1 {
		return 1
	}
	return int(inv.Run)
}
