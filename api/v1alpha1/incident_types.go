package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// LabelSource labels an Incident with the name of the source that sent it.
	LabelSource = "olorin.meal.github.io/source"
	// LabelFingerprint labels an Incident with the sender's alert fingerprint.
	LabelFingerprint = "olorin.meal.github.io/fingerprint"
	// LabelState labels an Incident with its spec.state, so the firing
	// incidents of a source can be listed without reading the resolved ones.
	LabelState = "olorin.meal.github.io/state"
)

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
}

// Incident is one episode of an alert.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=`.spec.service`
// +kubebuilder:printcolumn:name="AlertName",type=string,JSONPath=`.spec.alertName`
// +kubebuilder:printcolumn:name="StartsAt",type=date,JSONPath=`.spec.startsAt`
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
