package triage

import (
	"math"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
)

// Container waiting and termination reasons the rules look for, as the
// kubelet writes them. They are also valid row labels, so the Kubernetes
// source's cleaning leaves them as they are.
const (
	reasonCrashLoop = "CrashLoopBackOff"
	reasonOOMKilled = "OOMKilled"
)

// imagePullReasons are the waiting reasons of a container whose image cannot
// be had (the reasons evidence.ReadPodsImagePullFailing counts).
var imagePullReasons = []string{"ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull"}

// rules are the findings in the order they are stored and shown: that of the
// v1alpha1.Finding* constants. A rule returns the IDs of the records it
// follows from, or nil when it does not fire. It sees only usable records, so
// a comparison never holds because one side was not measured.
var rules = []struct {
	kind     v1alpha1.FindingKind
	sentence string
	cites    func(view) []string
}{
	{v1alpha1.FindingCrashLoop, "Containers are restarting in a crash loop.", func(v view) []string {
		waiting, ok := v.row(queryWaiting, reasonCrashLoop)
		if !ok {
			return nil
		}
		return v.also([]string{waiting}, queryRestarts)
	}},
	{v1alpha1.FindingImagePull, "Pods cannot pull their image.", func(v view) []string {
		if waiting, ok := v.row(queryWaiting, imagePullReasons...); ok {
			return []string{waiting}
		}
		return nil
	}},
	{v1alpha1.FindingOOMKilled, "Containers were killed for running out of memory.", func(v view) []string {
		if terminated, ok := v.row(queryTerminated, reasonOOMKilled); ok {
			return []string{terminated}
		}
		return nil
	}},
	{v1alpha1.FindingUnschedulable, "Pods cannot be scheduled onto a node.", func(v view) []string {
		return v.positive(queryUnschedulable)
	}},
	{v1alpha1.FindingReplicasNotReady, "Fewer replicas are ready than desired.", func(v view) []string {
		if !v.notReady() {
			return nil
		}
		return []string{v[queryDesired].ID, v[queryReady].ID}
	}},
	{v1alpha1.FindingRolloutInWindow, "A rollout started during the evidence window.", func(v view) []string {
		return v.also(v.positive(queryRevisions), queryRolloutAge)
	}},
	{v1alpha1.FindingAutoscalerAtMax, "The autoscaler is at its maximum.", func(v view) []string {
		wants, ok := v.value(queryHPADesired)
		maximum, okMax := v.value(queryHPAMax)
		if !ok || !okMax || wants < maximum {
			return nil
		}
		return []string{v[queryHPADesired].ID, v[queryHPAMax].ID}
	}},
	{v1alpha1.FindingRecurring, "This alert has fired for this service before.", func(v view) []string {
		return v.positive(queryEarlier)
	}},
	{v1alpha1.FindingConcurrentIncidents, "Other incidents are firing in the same cluster and environment.", func(v view) []string {
		return v.positive(queryElsewhere)
	}},
}

// Findings applies the fixed rules to the triage records (IDs T…, QueryIDs
// from Queries) and returns what they show, in the order of the
// v1alpha1.Finding* constants. A rule only fires on available records.
func Findings(records []evidence.Evidence) []Finding {
	v := usable(records)
	var out []Finding
	for _, r := range rules {
		if ids := r.cites(v); len(ids) > 0 {
			out = append(out, Finding{Kind: r.kind, Evidence: ids})
		}
	}
	return out
}

// Sentence is the fixed wording of a finding, without digits and ending in a
// full stop; "" for an unknown kind.
func Sentence(kind v1alpha1.FindingKind) string {
	for _, r := range rules {
		if r.kind == kind {
			return r.sentence
		}
	}
	return ""
}

// WantsLogs reports whether the records show trouble that justifies reading
// container logs: restarts, or fewer replicas ready than desired.
func WantsLogs(records []evidence.Evidence) bool {
	v := usable(records)
	return len(v.positive(queryRestarts)) > 0 || v.notReady()
}

// view holds the records a rule may use, by query ID.
type view map[string]evidence.Evidence

// usable picks the records the rules may follow from: those that are
// available and have an ID to cite. A record that is missing or in error is
// left out whatever value it carries, and so is a query that has more than
// one record: nothing says which of them a citation would mean. The rules
// look records up by built-in query ID, so a record of any other query is
// never read.
func usable(records []evidence.Evidence) view {
	count := make(map[string]int, len(records))
	for _, r := range records {
		count[r.QueryID]++
	}
	v := make(view, len(records))
	for _, r := range records {
		if r.State == evidence.StateAvailable && r.ID != "" && count[r.QueryID] == 1 {
			v[r.QueryID] = r
		}
	}
	return v
}

// value is the single measured value of a query's record. A table, or a value
// that is not a finite number, is not one.
func (v view) value(queryID string) (float64, bool) {
	r, ok := v[queryID]
	if !ok || len(r.Rows) > 0 || math.IsNaN(r.Value) || math.IsInf(r.Value, 0) {
		return 0, false
	}
	return r.Value, true
}

// positive returns the ID of a query's record when its value is above zero.
func (v view) positive(queryID string) []string {
	if n, ok := v.value(queryID); ok && n > 0 {
		return []string{v[queryID].ID}
	}
	return nil
}

// row returns the ID of a query's record when its table has a row with one of
// the labels that counts at least one pod. A row of zero says the reason was
// looked for and not found.
func (v view) row(queryID string, labels ...string) (string, bool) {
	r, ok := v[queryID]
	if !ok {
		return "", false
	}
	for _, row := range r.Rows {
		for _, l := range labels {
			if row.Label == l && row.Value > 0 {
				return r.ID, true
			}
		}
	}
	return "", false
}

// also appends the ID of another query's record to a rule's citations when
// the rule fired and that record holds a value: context a finding cites when
// it was measured and does without when it was not.
func (v view) also(ids []string, queryID string) []string {
	if _, ok := v.value(queryID); ok && len(ids) > 0 {
		return append(ids, v[queryID].ID)
	}
	return ids
}

// notReady reports whether fewer replicas are ready than desired, both
// measured.
func (v view) notReady() bool {
	desired, ok := v.value(queryDesired)
	ready, okReady := v.value(queryReady)
	return ok && okReady && ready < desired
}
