// Package triage is what the operator reads about a target workload on its
// own, without a playbook: a fixed set of reads and the findings that follow
// from them by fixed rules. It decides nothing and proposes nothing.
package triage

import (
	"slices"
	"strconv"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
)

// Finding is one thing the records show and the IDs of the records it
// follows from (all available).
type Finding struct {
	Kind     v1alpha1.FindingKind
	Evidence []string
}

// The built-in query IDs. The rules name their records by these, not by
// position, so the order of builtin alone decides the T… numbers.
const (
	queryDesired       = "triage.replicas_desired"
	queryReady         = "triage.replicas_ready"
	queryRestarts      = "triage.pods_restarts"
	queryWaiting       = "triage.pods_waiting"
	queryTerminated    = "triage.pods_terminated"
	queryUnschedulable = "triage.pods_unschedulable"
	queryRolloutAge    = "triage.rollout_age"
	queryRevisions     = "triage.rollout_revisions"
	queryHPADesired    = "triage.hpa_desired"
	queryHPAMax        = "triage.hpa_max"
	queryEvents        = "triage.events"
	queryEarlier       = "triage.earlier_episodes"
	queryElsewhere     = "triage.firing_elsewhere"
)

// builtin is the fixed set, in the order the records are numbered. The
// descriptions are printed in briefs and shown to the model, so they hold no
// number; the measured values are printed from the records.
var builtin = []evidence.Query{
	workload(queryDesired, "Desired replicas", "replicas", evidence.ReadDeploymentDesired),
	workload(queryReady, "Ready replicas", "replicas", evidence.ReadDeploymentReady),
	workload(queryRestarts, "Container restarts", "restarts", evidence.ReadPodsRestarts),
	workload(queryWaiting, "Pods waiting, by reason", "pods", evidence.ReadPodsWaitingByReason),
	workload(queryTerminated, "Pods last terminated in the window, by reason", "pods", evidence.ReadPodsTerminatedByReason),
	workload(queryUnschedulable, "Pods that cannot be scheduled", "pods", evidence.ReadPodsUnschedulable),
	workload(queryRolloutAge, "Age of the newest rollout", "s", evidence.ReadRolloutAge),
	workload(queryRevisions, "Rollouts started in the window", "revisions", evidence.ReadRolloutRevisionsInWindow),
	workload(queryHPADesired, "Replicas the autoscaler wants", "replicas", evidence.ReadHPADesired),
	workload(queryHPAMax, "Autoscaler maximum", "replicas", evidence.ReadHPAMax),
	workload(queryEvents, "Events about the workload, by reason", "events", evidence.ReadEventsByReason),
	stored(queryEarlier, "Earlier episodes of this alert", "episodes", evidence.ReadIncidentsEarlierEpisodes),
	stored(queryElsewhere, "Other incidents firing in this environment", "incidents", evidence.ReadIncidentsFiringElsewhere),
}

// workload is a built-in read of the Kubernetes source; a table read gets
// the shape the source answers it in.
func workload(id, description, unit, read string) evidence.Query {
	q := query(id, description, unit, evidence.SourceKubernetes, read)
	if evidence.IsTableRead(read) {
		q.Shape = evidence.ShapeTable
	}
	return q
}

// stored is a built-in read of the operator's own incident store.
func stored(id, description, unit, read string) evidence.Query {
	return query(id, description, unit, evidence.SourceOlorin, read)
}

// query fills what a catalogue file would carry and what LoadCatalog adds to
// an entry (series, maxAge), so a built-in entry reads like a loaded one.
// Neither source has an aggregate to apply; "last" says the value is the
// current one.
func query(id, description, unit, source, read string) evidence.Query {
	return evidence.Query{
		ID: id, Unit: unit, Aggregate: "last", Series: id, Description: description,
		Source: source, Read: read, MaxAge: evidence.DefaultMaxAge,
	}
}

// Queries returns the built-in reads in the order their records are numbered:
// the record of Queries()[i] is T<i+1>. The IDs start with "triage.", carry a
// description without digits, a unit, a source (kubernetes or olorin) and a
// read; table reads have shape table. The slice is a copy.
func Queries() []evidence.Query { return slices.Clone(builtin) }

// Describe is the description of a built-in query, as a brief prints it.
func Describe(queryID string) (string, bool) {
	for _, q := range builtin {
		if q.ID == queryID {
			return q.Description, true
		}
	}
	return "", false
}

// ID is the evidence ID of the record at position i of Queries: "T<i+1>".
// There is none before the first position.
func ID(i int) string {
	if i < 0 {
		return ""
	}
	return "T" + strconv.Itoa(i+1)
}
