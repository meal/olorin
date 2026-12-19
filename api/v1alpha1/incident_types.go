package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// LabelSource labels an Incident with the name of the source that sent it.
	LabelSource = "olorin.io/source"
	// LabelFingerprint labels an Incident with the sender's alert fingerprint.
	LabelFingerprint = "olorin.io/fingerprint"
	// LabelState labels an Incident with its spec.state, so the firing
	// incidents of a source can be listed without reading the resolved ones.
	LabelState = "olorin.io/state"
)

// AnnotationReinvestigate asks for another investigation of a firing
// incident. Its value is a token of the requester's choosing: the
// investigation controller runs again when the value differs from the one the
// stored investigation answered (status.investigation.request).
const AnnotationReinvestigate = "olorin.io/reinvestigate"

// MaxInvestigationRuns is how many investigations one episode may get: the
// first and the re-runs asked for with AnnotationReinvestigate.
const MaxInvestigationRuns = 5

// MaxRequestLength is the longest reinvestigate token that is honoured.
const MaxRequestLength = 64

// MaxTextLength is the longest alert name or stored label value, in
// characters; the receiver cuts longer values to at most this many bytes.
const MaxTextLength = 256

// LabelValue is the value of a stored alert label: free text, bounded.
// +kubebuilder:validation:MaxLength=256
type LabelValue string

// IncidentState is what the receiver last learned from the sender.
// +kubebuilder:validation:Enum=firing;resolved
type IncidentState string

const (
	StateFiring   IncidentState = "firing"
	StateResolved IncidentState = "resolved"
)

// IncidentPhase is the lifecycle phase the controller derives.
type IncidentPhase string

const (
	PhaseFiring     IncidentPhase = "Firing"
	PhaseResolved   IncidentPhase = "Resolved"
	PhaseSuperseded IncidentPhase = "Superseded"
)

// Condition types set by the controller.
const (
	ConditionResolved   = "Resolved"
	ConditionSuperseded = "Superseded"
)

// IncidentSpec is written only by the receiver. Identity fields are immutable.
// +kubebuilder:validation:XValidation:rule="self.source == oldSelf.source && self.cluster == oldSelf.cluster && self.environment == oldSelf.environment && self.alertName == oldSelf.alertName && self.service == oldSelf.service && self.fingerprint == oldSelf.fingerprint && self.startsAt == oldSelf.startsAt",message="identity fields are immutable"
// +kubebuilder:validation:XValidation:rule="has(self.labels) == has(oldSelf.labels) && (!has(self.labels) || self.labels == oldSelf.labels)",message="labels are immutable"
// +kubebuilder:validation:XValidation:rule="oldSelf.state != 'resolved' || self.state == 'resolved'",message="a resolved incident cannot return to firing"
type IncidentSpec struct {
	// Source is the name of the configured webhook source.
	// +kubebuilder:validation:MinLength=1
	Source string `json:"source"`
	// Cluster comes from the source's configuration, never from the alert.
	// +kubebuilder:validation:MinLength=1
	Cluster string `json:"cluster"`
	// Environment comes from the source's configuration, never from the alert.
	// +kubebuilder:validation:MinLength=1
	Environment string `json:"environment"`
	// AlertName is the alert rule name: free text, at most 256 characters.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	AlertName string `json:"alertName"`
	// Service is the affected service; it must be on the source's allow-list.
	// +kubebuilder:validation:MinLength=1
	Service string `json:"service"`
	// Fingerprint is the sender's identity for the alert series.
	// +kubebuilder:validation:MinLength=1
	Fingerprint string `json:"fingerprint"`
	// StartsAt is when this episode of the alert started.
	StartsAt metav1.Time `json:"startsAt"`
	// Labels holds only the alert label keys the source's configuration lists.
	// Values are free text.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	Labels map[string]LabelValue `json:"labels,omitempty"`
	// State is firing or resolved.
	State IncidentState `json:"state"`
	// EndsAt is set when the alert resolved.
	// +optional
	EndsAt *metav1.Time `json:"endsAt,omitempty"`
	// FirstReceivedAt is the receiver clock at the first delivery.
	FirstReceivedAt metav1.Time `json:"firstReceivedAt"`
	// LastReceivedAt is the receiver clock at the latest delivery.
	LastReceivedAt metav1.Time `json:"lastReceivedAt"`
}

// IncidentStatus is written only by the controller.
type IncidentStatus struct {
	// Phase is the derived lifecycle phase.
	// +optional
	Phase IncidentPhase `json:"phase,omitempty"`
	// Conditions are Resolved and Superseded.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ObservedGeneration is the generation the controller last acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Investigation is written once, by the investigation controller, for a
	// firing episode. The lifecycle controller never sets it.
	// +optional
	Investigation *Investigation `json:"investigation,omitempty"`
	// Delivery records the Slack message for this incident. Only the Slack
	// process writes it.
	// +optional
	Delivery *Delivery `json:"delivery,omitempty"`
}

// DeliveryState says whether the last delivery attempt succeeded.
// +kubebuilder:validation:Enum=Delivered;Failed
type DeliveryState string

const (
	// DeliveryDelivered means the message was posted or edited.
	DeliveryDelivered DeliveryState = "Delivered"
	// DeliveryFailed means the last attempt failed; ErrorClass says how.
	DeliveryFailed DeliveryState = "Failed"
)

// Delivery is where an incident's Slack message is and how delivery went.
// Slack's error text is never stored.
type Delivery struct {
	// Channel is the channel the message was posted to.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	Channel string `json:"channel,omitempty"`
	// TS is the message's timestamp, Slack's identifier for it.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	TS string `json:"ts,omitempty"`
	// Hash identifies the content last delivered.
	// +optional
	// +kubebuilder:validation:MaxLength=80
	Hash string `json:"hash,omitempty"`
	// DeliveredAt is when the last successful call completed.
	// +optional
	DeliveredAt *metav1.Time `json:"deliveredAt,omitempty"`
	// Closed is set once the message is final; it is never edited again.
	// +optional
	Closed bool `json:"closed,omitempty"`
	// +optional
	State DeliveryState `json:"state,omitempty"`
	// ErrorClass is set only when State is Failed.
	// +optional
	// +kubebuilder:validation:Enum=unreachable;timeout;rate_limited;auth;channel;rejected;""
	ErrorClass string `json:"errorClass,omitempty"`
	// Attempts counts consecutive failed attempts.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Attempts int32 `json:"attempts,omitempty"`
}

// Limits of the stored investigation.
const (
	MaxEvidenceRecords = 32
	MaxTimelineEvents  = 10
	MaxHypothesis      = 512 // characters
)

// InvestigationOutcome summarises how far an investigation got.
// +kubebuilder:validation:Enum=Complete;Partial;NoProcedure;NoTarget
type InvestigationOutcome string

const (
	// OutcomeComplete means every evidence record is available.
	OutcomeComplete InvestigationOutcome = "Complete"
	// OutcomePartial means at least one evidence record is not available.
	OutcomePartial InvestigationOutcome = "Partial"
	// OutcomeNoProcedure means no playbook applies; nothing was read.
	OutcomeNoProcedure InvestigationOutcome = "NoProcedure"
	// OutcomeNoTarget means the service is not in the configuration.
	OutcomeNoTarget InvestigationOutcome = "NoTarget"
)

// TimelineState says how much of the event timeline could be read.
// +kubebuilder:validation:Enum=Complete;Truncated;Unavailable
type TimelineState string

const (
	// TimelineComplete means every event in the namespace was listed.
	TimelineComplete TimelineState = "Complete"
	// TimelineTruncated means the namespace held more events than were
	// listed (2,000); the timeline holds those found and may be incomplete.
	TimelineTruncated TimelineState = "Truncated"
	// TimelineUnavailable means the events were not read: the list failed or
	// the run's deadline had passed.
	TimelineUnavailable TimelineState = "Unavailable"
)

// Investigation is the evidence read for one episode and the decision taken
// from it.
type Investigation struct {
	Outcome     InvestigationOutcome `json:"outcome"`
	StartedAt   metav1.Time          `json:"startedAt"`
	CompletedAt metav1.Time          `json:"completedAt"`
	// Window is the time range the evidence covers.
	// +optional
	Window *TimeWindow `json:"window,omitempty"`
	// Target is the workload the evidence was read from.
	// +optional
	Target *InvestigationTarget `json:"target,omitempty"`
	// Playbook is the procedure that applied.
	// +optional
	Playbook *PlaybookRef `json:"playbook,omitempty"`
	// CatalogRevision identifies the query catalogue the evidence was read with.
	// +optional
	CatalogRevision string `json:"catalogRevision,omitempty"`
	// Evidence holds one record per playbook query, E1… in playbook order.
	// +optional
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MaxItems=32
	Evidence []EvidenceRecord `json:"evidence,omitempty"`
	// Decision is the single next step the playbook allows.
	// +optional
	Decision *DecisionRecord `json:"decision,omitempty"`
	// Timeline holds Kubernetes events about the target, oldest first. Their
	// text is untrusted.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	Timeline []TimelineEvent `json:"timeline,omitempty"`
	// TimelineState says whether the timeline is complete. Set when the
	// investigation read evidence; absent for NoProcedure and NoTarget and in
	// records written before the field existed.
	// +optional
	TimelineState TimelineState `json:"timelineState,omitempty"`
	// Advice is written once, by the advice controller, after the rest of
	// the investigation. It is the model's assessment and never changes the
	// decision.
	// +optional
	Advice *Advice `json:"advice,omitempty"`
	// Triage holds the built-in reads of the target workload and what they
	// show. Set only when triage is enabled and the target is known.
	// +optional
	Triage *Triage `json:"triage,omitempty"`
	// Run counts the investigations of this episode. Absent means the first.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=5
	Run int32 `json:"run,omitempty"`
	// Request is the value of the reinvestigate annotation this investigation
	// answered; empty when the annotation was absent.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Request string `json:"request,omitempty"`
}

// Limits of the stored triage.
const (
	MaxTriageRecords = 16
	MaxFindings      = 12
	MaxFindingRefs   = 4
	MaxLogExcerpts   = 2
	MaxLogPatterns   = 5
	MaxLogSample     = 200 // bytes
)

// Triage is what the operator reads about the target workload on its own,
// without a playbook: a fixed set of records T1, T2, … and the findings that
// follow from them by fixed rules. It never changes the decision.
type Triage struct {
	// Records are the built-in reads, T1… in a fixed order.
	// +optional
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MaxItems=16
	Records []EvidenceRecord `json:"records,omitempty"`
	// Findings are what the records show, each from a fixed vocabulary and
	// citing the records it follows from.
	// +optional
	// +kubebuilder:validation:MaxItems=12
	Findings []Finding `json:"findings,omitempty"`
	// Logs are reduced excerpts of container logs, L1, L2. Read only when
	// log reading is enabled and the workload shows trouble. Their text is
	// untrusted.
	// +optional
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MaxItems=2
	Logs []LogExcerpt `json:"logs,omitempty"`
}

// FindingKind names one thing triage can find.
// +kubebuilder:validation:Enum=CrashLoop;ImagePull;OOMKilled;Unschedulable;ReplicasNotReady;RolloutInWindow;AutoscalerAtMax;Recurring;ConcurrentIncidents
type FindingKind string

// The findings, in the order they are stored and shown.
const (
	// FindingCrashLoop: a container of the target is waiting in CrashLoopBackOff.
	FindingCrashLoop FindingKind = "CrashLoop"
	// FindingImagePull: a container of the target cannot pull its image.
	FindingImagePull FindingKind = "ImagePull"
	// FindingOOMKilled: a container of the target was last terminated for
	// exceeding its memory limit, inside the window.
	FindingOOMKilled FindingKind = "OOMKilled"
	// FindingUnschedulable: a pod of the target cannot be scheduled.
	FindingUnschedulable FindingKind = "Unschedulable"
	// FindingReplicasNotReady: fewer replicas are ready than desired.
	FindingReplicasNotReady FindingKind = "ReplicasNotReady"
	// FindingRolloutInWindow: the target got a new ReplicaSet inside the window.
	FindingRolloutInWindow FindingKind = "RolloutInWindow"
	// FindingAutoscalerAtMax: the target's autoscaler wants its maximum.
	FindingAutoscalerAtMax FindingKind = "AutoscalerAtMax"
	// FindingRecurring: earlier episodes of this alert for this service are stored.
	FindingRecurring FindingKind = "Recurring"
	// FindingConcurrentIncidents: other incidents are firing in the same
	// cluster and environment.
	FindingConcurrentIncidents FindingKind = "ConcurrentIncidents"
)

// Finding is one thing triage found and the triage records it follows from.
type Finding struct {
	Kind FindingKind `json:"kind"`
	// Evidence lists triage record IDs (T…); every one is available.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4
	Evidence []string `json:"evidence"`
}

// LogExcerpt is the reduced tail of one container's log. Samples are log
// text: untrusted, cleaned, cut, and with long token-like strings replaced.
type LogExcerpt struct {
	// ID is L1 or L2.
	ID string `json:"id"`
	// +kubebuilder:validation:MaxLength=253
	Pod string `json:"pod"`
	// +kubebuilder:validation:MaxLength=63
	Container string `json:"container"`
	// Previous is set when the log is that of the container's previous,
	// terminated instance.
	// +optional
	Previous bool `json:"previous,omitempty"`
	// +kubebuilder:validation:Enum=available;missing;error
	State string `json:"state"`
	// ErrorClass is set only when State is error: unreachable, timeout,
	// forbidden or bad_response.
	// +optional
	ErrorClass string `json:"errorClass,omitempty"`
	// Lines is how many lines were read.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Lines int32 `json:"lines,omitempty"`
	// Truncated is set when the tail was cut at the byte limit, so fewer
	// lines than asked for were read.
	// +optional
	Truncated bool `json:"truncated,omitempty"`
	// Patterns are the most frequent line shapes, most frequent first.
	// +optional
	// +kubebuilder:validation:MaxItems=5
	Patterns []LogPattern `json:"patterns,omitempty"`
}

// LogPattern is a group of log lines that differ only in numbers and
// identifiers, with the newest line of the group as its sample.
type LogPattern struct {
	// +kubebuilder:validation:Minimum=1
	Count int32 `json:"count"`
	// +kubebuilder:validation:MaxLength=200
	Sample string `json:"sample"`
}

// Limits of the stored advice.
const (
	// MaxAdviceReads bounds the reads of a two-step assessment;
	// MaxAgentReads those of an agent's (the playbook's read and the
	// model's).
	MaxAdviceReads      = 5
	MaxAgentReads       = 13
	MaxAgentRounds      = 6
	MaxAdviceHypotheses = 3
	MaxAdviceText       = 300 // characters
	MaxAdviceCitations  = 16  // records one hypothesis cites
)

// AdviceState says how an assessment ended.
// +kubebuilder:validation:Enum=Complete;Rejected;NoEvidence;Failed
type AdviceState string

const (
	// AdviceComplete means at least one hypothesis passed the checks.
	AdviceComplete AdviceState = "Complete"
	// AdviceRejected means the model answered but every hypothesis failed
	// the checks.
	AdviceRejected AdviceState = "Rejected"
	// AdviceNoEvidence means no record was available, so the model was not
	// asked for hypotheses.
	AdviceNoEvidence AdviceState = "NoEvidence"
	// AdviceFailed means a model call failed; ErrorClass says how.
	AdviceFailed AdviceState = "Failed"
)

// AdviceModeAgent marks an assessment made by the agent: several rounds of
// reads, then hypotheses with a confidence and explanations ruled out. An
// empty mode is the two-step assessment.
const AdviceModeAgent = "agent"

// Confidence levels of an agent's hypothesis.
const (
	ConfidenceLow    = "low"
	ConfidenceMedium = "medium"
	ConfidenceHigh   = "high"
)

// Who asked for an extra read.
const (
	RequestedByPlaybook = "playbook"
	RequestedByModel    = "model"
)

// Advice is a language model's assessment of an investigation: the extra
// reads made for it and the hypotheses that passed the operator's checks.
type Advice struct {
	State AdviceState `json:"state"`
	// ErrorClass is set only when State is Failed: unreachable, timeout,
	// bad_response or forbidden.
	// +optional
	ErrorClass string `json:"errorClass,omitempty"`
	// Model is the model name as configured.
	Model string `json:"model"`
	// PromptRevision identifies the prompts the model was asked with.
	PromptRevision string      `json:"promptRevision"`
	StartedAt      metav1.Time `json:"startedAt"`
	CompletedAt    metav1.Time `json:"completedAt"`
	// Mode is "agent" for an agent's assessment, empty for the two-step one.
	// +optional
	// +kubebuilder:validation:Enum=agent;""
	Mode string `json:"mode,omitempty"`
	// Rounds is how many times the agent was asked which reads to make.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=6
	Rounds int32 `json:"rounds,omitempty"`
	// Reads are the records read for the assessment, numbered after the
	// investigation's own, each with RequestedBy set. A two-step assessment
	// holds at most 5, an agent's at most 13.
	// +optional
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MaxItems=13
	Reads []EvidenceRecord `json:"reads,omitempty"`
	// Hypotheses are the model's explanations that passed the checks.
	// +optional
	// +kubebuilder:validation:MaxItems=3
	Hypotheses []AdviceHypothesis `json:"hypotheses,omitempty"`
	// Dropped counts the hypotheses that failed the checks.
	// +optional
	Dropped int32 `json:"dropped,omitempty"`
	// RuledOut are explanations the agent says the evidence speaks against,
	// checked like hypotheses. Set only by the agent.
	// +optional
	// +kubebuilder:validation:MaxItems=3
	RuledOut []AdviceHypothesis `json:"ruledOut,omitempty"`
}

// AdviceHypothesis is one explanation and the records it cites.
type AdviceHypothesis struct {
	// +kubebuilder:validation:MaxLength=300
	Text string `json:"text"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Evidence []string `json:"evidence"`
	// Confidence is the agent's own estimate; never set by the two-step
	// assessment or on a ruled-out explanation.
	// +optional
	// +kubebuilder:validation:Enum=low;medium;high;""
	Confidence string `json:"confidence,omitempty"`
}

// TimeWindow is the closed range [start, end].
type TimeWindow struct {
	Start metav1.Time `json:"start"`
	End   metav1.Time `json:"end"`
}

// InvestigationTarget is the Deployment an investigation read.
type InvestigationTarget struct {
	Namespace  string `json:"namespace"`
	Deployment string `json:"deployment"`
}

// PlaybookRef names the playbook file an investigation used.
type PlaybookRef struct {
	ID      string `json:"id"`
	Version int32  `json:"version"`
	// Revision is the digest of the playbook file.
	Revision string `json:"revision"`
}

// EvidenceRecord is one measurement. Value is a decimal string that parses
// back to the measured float exactly; only an error class is kept, never a
// source's error text.
type EvidenceRecord struct {
	ID      string `json:"id"`
	QueryID string `json:"queryID"`
	Source  string `json:"source"`
	// +kubebuilder:validation:Enum=available;missing;error
	State string `json:"state"`
	// Value is set for a single measurement; a table has Rows instead.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	Value string `json:"value,omitempty"`
	// Rows is a table measurement, largest value first.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	Rows []EvidenceRow `json:"rows,omitempty"`
	// Truncated is set when the table had more rows than are kept.
	// +optional
	Truncated bool `json:"truncated,omitempty"`
	// +optional
	Unit string `json:"unit,omitempty"`
	// ObservedAt is the time of the point the value came from; for a table,
	// the latest among its rows.
	// +optional
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
	// ErrorClass is set only when State is error: unreachable, timeout,
	// bad_query, multiple_series, bad_response, not_a_number,
	// source_disabled, forbidden, or not_attempted for a query that was not
	// sent.
	// +optional
	ErrorClass string `json:"errorClass,omitempty"`
	// RequestedBy is set only on a read made for the advice: playbook or
	// model.
	// +optional
	// +kubebuilder:validation:Enum=playbook;model
	RequestedBy string `json:"requestedBy,omitempty"`
}

// EvidenceRow is one line of a table measurement. Label is text from a
// metric label reduced to letters, digits and _ . : / -, at most 63 bytes;
// Value is formatted like EvidenceRecord.Value.
type EvidenceRow struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.:/-]+$`
	Label string `json:"label"`
	// +kubebuilder:validation:MaxLength=32
	Value string `json:"value"`
}

// DecisionRecord is the next step chosen from the evidence.
type DecisionRecord struct {
	// +kubebuilder:validation:Enum=action;query;none
	Kind string `json:"kind"`
	// +optional
	ActionID string `json:"actionID,omitempty"`
	// +optional
	QueryID string `json:"queryID,omitempty"`
	// Hypothesis is the playbook's text, cut to 512 characters.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Hypothesis string `json:"hypothesis,omitempty"`
	// Missing lists the evidence IDs that were not available.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Missing []string `json:"missing,omitempty"`
	// FailedCondition is the query ID of the condition that blocked the action.
	// +optional
	FailedCondition string `json:"failedCondition,omitempty"`
}

// TimelineEvent is one Kubernetes event, cleaned and cut. Its text is
// untrusted.
type TimelineEvent struct {
	Time metav1.Time `json:"time"`
	// +optional
	// +kubebuilder:validation:MaxLength=32
	Type string `json:"type,omitempty"`
	// Object is "<Kind>/<name>".
	// +optional
	// +kubebuilder:validation:MaxLength=320
	Object string `json:"object,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Reason string `json:"reason,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`
}

// Incident is one episode of an alert.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=`.spec.service`
// +kubebuilder:printcolumn:name="AlertName",type=string,JSONPath=`.spec.alertName`
// +kubebuilder:printcolumn:name="StartsAt",type=date,JSONPath=`.spec.startsAt`
// +kubebuilder:printcolumn:name="Decision",type=string,JSONPath=`.status.investigation.decision.kind`
type Incident struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   IncidentSpec   `json:"spec"`
	Status IncidentStatus `json:"status,omitempty"`
}

// IncidentList is a list of Incidents.
// +kubebuilder:object:root=true
type IncidentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Incident `json:"items"`
}
