// Package triage is what the operator reads about a target workload on its
// own, without a playbook: a fixed set of reads and the findings that follow
// from them by fixed rules. It decides nothing and proposes nothing.
package triage

import (
	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
)

// Finding is one thing the records show and the IDs of the records it
// follows from (all available).
type Finding struct {
	Kind     v1alpha1.FindingKind
	Evidence []string
}

// Queries returns the built-in reads in the order their records are numbered:
// the record of Queries()[i] is T<i+1>. The IDs start with "triage.", carry a
// description without digits, a unit, a source (kubernetes or olorin) and a
// read; table reads have shape table. The slice is a copy.
func Queries() []evidence.Query { return nil }

// Describe is the description of a built-in query, as a brief prints it.
func Describe(queryID string) (string, bool) { return "", false }

// ID is the evidence ID of the record at position i of Queries: "T<i+1>".
func ID(i int) string { return "" }

// Findings applies the fixed rules to the triage records (IDs T…, QueryIDs
// from Queries) and returns what they show, in the order of the
// v1alpha1.Finding* constants. A rule only fires on available records.
func Findings(records []evidence.Evidence) []Finding { return nil }

// Sentence is the fixed wording of a finding, without digits and ending in a
// full stop; "" for an unknown kind.
func Sentence(kind v1alpha1.FindingKind) string { return "" }

// WantsLogs reports whether the records show trouble that justifies reading
// container logs: restarts, or fewer replicas ready than desired.
func WantsLogs(records []evidence.Evidence) bool { return false }
