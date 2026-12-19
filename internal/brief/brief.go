// Package brief builds the structured incident brief and renders it as text.
// Free text never carries its own numbers: the renderer prints measurements
// straight from evidence and rejects anything it cannot trace back.
package brief

import (
	"time"

	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

// Alert is the normalized alert an investigation starts from. EndsAt is set
// only for a resolved alert whose end is known.
type Alert struct {
	Alertname, Service, Environment, Namespace, Fingerprint, Status string
	StartsAt, ReceivedAt, EndsAt                                    time.Time
}

// StatusResolved is the Status of an alert that has resolved.
const StatusResolved = "resolved"

// Event is one entry of the bounded incident timeline.
type Event struct {
	T                     time.Time
	Kind, Object, Message string
}

// Fact is a statement backed by evidence. The label holds no measurements.
type Fact struct {
	Label        string
	EvidenceRefs []string
}

// Hypothesis is an explanation with the evidence it rests on. Confidence is
// set only on an agent's hypothesis: low, medium or high.
type Hypothesis struct {
	Text         string
	EvidenceRefs []string
	Confidence   string
}

// Finding is something triage found: a fixed sentence without numbers and
// the triage records (T…) it follows from.
type Finding struct {
	Kind         string
	Text         string
	EvidenceRefs []string
}

// LogPattern is a group of similar log lines and the newest of them.
type LogPattern struct {
	Count  int
	Sample string
}

// LogExcerpt is the reduced tail of one container's log. Its samples are
// untrusted text.
type LogExcerpt struct {
	ID, Pod, Container string
	Previous           bool
	// Unavailable, when set, says why the log could not be read; Patterns
	// is then empty.
	Unavailable string
	Lines       int
	Truncated   bool
	Patterns    []LogPattern
}

// Assessment is a language model's reading of the evidence. It is shown
// after the rule-based hypothesis and never changes anything above it.
// Unavailable, when set, says why there is no assessment; Withheld means a
// stored assessment failed its checks and is not shown. Otherwise
// Hypotheses hold the model's text, each citing available records.
type Assessment struct {
	Model       string
	Unavailable string
	Withheld    bool
	Hypotheses  []Hypothesis
	// Agent is set for an agent's assessment; Rounds is then how often it
	// was asked for reads and RuledOut what it says the evidence speaks
	// against.
	Agent    bool
	Rounds   int
	RuledOut []Hypothesis
}

// Who asked for a record read for the assessment (Evidence.RequestedBy).
const (
	RequestedByPlaybook = "playbook"
	RequestedByModel    = "model"
)

// Why an assessment is not shown, as the brief words it.
const (
	AssessmentRejected   = "the answer failed the checks"
	AssessmentNoEvidence = "nothing could be measured"
)

// Why a log excerpt is not shown (LogExcerpt.Unavailable). The two that
// follow a failed read are completed with the read's error class by
// LogUnavailable; none of them holds text from the cluster.
const (
	// LogMissing: the container had not started, its pod was gone or its
	// log was empty.
	LogMissing = "there was no log to read"
	// LogUnreadable: the read of this container's log failed.
	LogUnreadable = "the log could not be read"
	// LogContainersUnknown: the workload's containers could not be listed,
	// so the excerpt names no pod and no container.
	LogContainersUnknown = "the containers of the workload could not be listed"
)

// LogUnavailable words a failed log read: reason is LogUnreadable or
// LogContainersUnknown, class the error class of the read.
func LogUnavailable(reason, class string) string { return reason + ": " + class }

// Limits of what a brief shows of triage and of an agent's assessment. They
// are the stored record's (api/v1alpha1), repeated here so that a brief
// built from anything else is held to them too.
const (
	MaxLogExcerpts   = 2
	MaxLogPatterns   = 5
	MaxLogSample     = 200 // bytes of one sample
	MaxPodName       = 253 // bytes
	MaxContainerName = 63  // bytes
	MaxRuledOut      = 3
	MaxRounds        = 6
)

// The confidence an agent may state in a hypothesis.
const (
	ConfidenceLow    = "low"
	ConfidenceMedium = "medium"
	ConfidenceHigh   = "high"
)

// RunbookRef pins the procedure a recommendation comes from.
type RunbookRef struct {
	ID       string
	Version  int
	Path     string
	Revision string
}

// NextStep is the single recommended step: a catalogue read or an allowed
// action. Action and Verify are the typed structures an executor would use;
// they are set only for an action step and are never executed by a brief.
// Withheld marks an action step recorded by a procedure that has since
// changed: it names the action ID only and carries no typed action.
type NextStep struct {
	Kind     playbook.StepKind
	ID       string
	Summary  string
	Action   *playbook.Action
	Verify   *playbook.Verify
	Withheld bool
}

// Brief is everything an on-call engineer is shown for one incident.
type Brief struct {
	Notice          string // printed as the first line when set
	ExecutionNote   string // "" → "replay does not execute it"
	Alert           Alert
	Impact          Fact // statement; refs are [baseline, symptom] when both are available
	Facts           []Fact
	Hypotheses      []Hypothesis
	Assessment      *Assessment // nil: no model was asked, nothing is printed
	MissingEvidence []string    // evidence IDs
	RunbookRef      *RunbookRef
	HistoryRefs     []string // verified outcome records; none exist yet
	NextStep        NextStep
	Timeline        []Event
	// TimelineState is "" for a timeline that holds every event found (the
	// replay's), TimelineTruncated or TimelineUnavailable.
	TimelineState string
	Evidence      []evidence.Evidence
	// Findings, Triage and Logs are what triage stored: the findings, the
	// triage records they cite (IDs T…, also resolvable through Evidence's
	// rules) and the log excerpts (IDs L…). All empty without triage.
	Findings []Finding
	Triage   []evidence.Evidence
	Logs     []LogExcerpt
	// Run is the investigation's number when it is not the first.
	Run int
}

// Timeline states other than complete.
const (
	// TimelineTruncated: more events existed than were listed.
	TimelineTruncated = "truncated"
	// TimelineUnavailable: the events could not be read; Timeline is empty.
	TimelineUnavailable = "unavailable"
)

// ImpactNotAssessed is the impact statement used when no procedure matches.
const ImpactNotAssessed = "No procedure matches this alert, so its impact has not been assessed."

// ImpactNothingMeasured is the impact statement when the service is not configured.
const ImpactNothingMeasured = "Impact has not been assessed because nothing was measured."

// ImpactWithheld is the impact statement when the procedure changed since the investigation.
const ImpactWithheld = "Not shown, because the procedure changed after this incident was investigated."

// Build assembles a brief from a decision and the evidence behind it.
// pb may be nil when no procedure matches; the brief then recommends nothing.
// Timeline events after the alert was received are dropped.
func Build(a Alert, tl []Event, pb *playbook.Playbook, d playbook.Decision,
	ev []evidence.Evidence, cat *evidence.Catalog) Brief {
	b := Brief{Alert: a, Evidence: ev, NextStep: NextStep{Kind: playbook.StepNone}}
	for _, e := range tl {
		if !e.T.After(a.ReceivedAt) {
			b.Timeline = append(b.Timeline, e)
		}
	}

	available := make(map[string]string, len(ev)) // query ID -> evidence ID of a single value
	for _, e := range ev {
		if e.State != evidence.StateAvailable {
			continue
		}
		if !isTable(e) {
			// A table is a fact like any other, but never impact evidence
			// or the basis of a condition.
			available[e.QueryID] = e.ID
		}
		b.Facts = append(b.Facts, Fact{Label: Describe(cat, e.QueryID), EvidenceRefs: []string{e.ID}})
	}

	if pb == nil {
		b.Impact = Fact{Label: ImpactNotAssessed}
		return b
	}

	b.Impact = Fact{Label: pb.Impact.Statement}
	if base, sym := available[pb.Impact.Baseline], available[pb.Impact.Symptom]; base != "" && sym != "" {
		b.Impact.EvidenceRefs = []string{base, sym}
	}
	b.RunbookRef = &RunbookRef{ID: pb.ID, Version: pb.Version, Path: pb.Path, Revision: pb.Revision}
	b.MissingEvidence = d.Missing

	h := Hypothesis{Text: d.Hypothesis}
	switch d.Kind {
	case playbook.StepAction:
		for _, c := range pb.Conditions {
			h.EvidenceRefs = appendRef(h.EvidenceRefs, available[c.Evidence])
		}
		b.NextStep = NextStep{Kind: d.Kind, ID: d.ActionID, Action: &pb.Action, Verify: &pb.Verify}
	case playbook.StepQuery:
		if d.FailedCondition != nil {
			h.EvidenceRefs = appendRef(h.EvidenceRefs, available[d.FailedCondition.Evidence])
		}
		b.NextStep = NextStep{Kind: d.Kind, ID: d.QueryID, Summary: "Read: " + Describe(cat, d.QueryID)}
	}
	if h.Text != "" {
		b.Hypotheses = []Hypothesis{h}
	}
	return b
}

// isTable reports whether e is an available table measurement.
func isTable(e evidence.Evidence) bool {
	return e.State == evidence.StateAvailable && len(e.Rows) > 0
}

func appendRef(refs []string, id string) []string {
	if id == "" {
		return refs
	}
	return append(refs, id)
}

// triageDescriptions are the descriptions of the built-in triage queries, by
// query ID: those of triage.Queries. They are repeated here because this
// package is also built into the replay, which links no Kubernetes code, and
// the triage package does; a test of the investigate package holds the two
// to each other. Like every description they hold no number.
var triageDescriptions = map[string]string{
	"triage.replicas_desired":   "Desired replicas",
	"triage.replicas_ready":     "Ready replicas",
	"triage.pods_restarts":      "Container restarts",
	"triage.pods_waiting":       "Pods waiting, by reason",
	"triage.pods_terminated":    "Pods last terminated in the window, by reason",
	"triage.pods_unschedulable": "Pods that cannot be scheduled",
	"triage.rollout_age":        "Age of the newest rollout",
	"triage.rollout_revisions":  "Rollouts started in the window",
	"triage.hpa_desired":        "Replicas the autoscaler wants",
	"triage.hpa_max":            "Autoscaler maximum",
	"triage.events":             "Events about the workload, by reason",
	"triage.earlier_episodes":   "Earlier episodes of this alert",
	"triage.firing_elsewhere":   "Other incidents firing in this environment",
}

// Describe is the description of a query: the catalogue's when the catalogue
// defines the query, else the fixed one of a built-in triage query, or the
// query's ID when neither has one. The catalogue comes first because nothing
// keeps it from naming a query like a built-in one, and whoever passes a
// catalogue describes a record of a catalogue query; a triage record is
// described with a nil cat, which leaves only the built-in queries.
func Describe(cat *evidence.Catalog, queryID string) string {
	if cat != nil {
		if q, ok := cat.Query(queryID); ok && q.Description != "" {
			return q.Description
		}
	}
	if d, ok := triageDescriptions[queryID]; ok {
		return d
	}
	return queryID
}
