package investigate

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/meal/olorin/api/v1alpha1"
)

// Metrics counts investigations and assessments once their result is
// written, and model calls as they happen.
type Metrics struct {
	investigations       *prometheus.CounterVec
	duration             prometheus.Histogram
	evidence             *prometheus.CounterVec
	eventListFailures    prometheus.Counter
	eventListTruncations prometheus.Counter
	notApplied           *prometheus.CounterVec
	reruns               *prometheus.CounterVec
	findings             *prometheus.CounterVec
	logExcerpts          *prometheus.CounterVec

	assessments       *prometheus.CounterVec
	modelCallDuration *prometheus.HistogramVec
	tokens            *prometheus.CounterVec
	hypothesesDropped prometheus.Counter
}

// Reasons a matching playbook is not applied.
const (
	reasonTargetMismatch = "target_mismatch"
	reasonAmbiguous      = "ambiguous"
)

// NewMetrics creates the metrics and registers them with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	opts := func(name, help string) prometheus.CounterOpts {
		return prometheus.CounterOpts{Namespace: "olorin", Subsystem: "investigation", Name: name, Help: help}
	}
	m := &Metrics{
		investigations: prometheus.NewCounterVec(opts("investigations_total",
			"Investigations written, by outcome."), []string{"outcome"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "olorin", Subsystem: "investigation", Name: "duration_seconds",
			Help:    "Time from the start of a run to its written result.",
			Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60},
		}),
		evidence: prometheus.NewCounterVec(opts("evidence_records_total",
			"Evidence records written, by source and state."), []string{"source", "state"}),
		eventListFailures: prometheus.NewCounter(opts("event_list_failures_total",
			"Investigations whose Kubernetes event list failed; their timeline is empty.")),
		eventListTruncations: prometheus.NewCounter(opts("event_list_truncations_total",
			"Investigations whose namespace held more events than were listed; the timeline holds what was found.")),
		notApplied: prometheus.NewCounterVec(opts("playbooks_not_applied_total",
			"Incidents whose matching playbook was not applied, by reason: target_mismatch (its action target is not the configured target of the service) or ambiguous (several playbooks match)."),
			[]string{"reason"}),
		reruns: prometheus.NewCounterVec(opts("reruns_total",
			"Requests for another investigation, by result: started (the new investigation was written), limit (the incident has had all its investigations) or invalid (the annotation's value is not a token)."),
			[]string{"result"}),
		findings: prometheus.NewCounterVec(opts("triage_findings_total",
			"Triage findings in written investigations, by kind."), []string{"kind"}),
		logExcerpts: prometheus.NewCounterVec(opts("log_excerpts_total",
			"Log excerpts in written investigations, by state."), []string{"state"}),
	}
	advice := func(name, help string) prometheus.CounterOpts {
		return prometheus.CounterOpts{Namespace: "olorin", Subsystem: "advice", Name: name, Help: help}
	}
	m.assessments = prometheus.NewCounterVec(advice("assessments_total",
		"Assessments written, by state: Complete, Rejected, NoEvidence or Failed."), []string{"state"})
	m.modelCallDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "olorin", Subsystem: "advice", Name: "model_call_duration_seconds",
		Help:    "Duration of one call to the model, by step: reads or hypotheses.",
		Buckets: []float64{0.5, 1, 2.5, 5, 10, 20, 30, 60, 90, 120, 300},
	}, []string{"step"})
	m.tokens = prometheus.NewCounterVec(advice("tokens_total",
		"Tokens the model server reported, by step (reads or hypotheses) and kind (prompt or completion)."),
		[]string{"step", "kind"})
	m.hypothesesDropped = prometheus.NewCounter(advice("hypotheses_dropped_total",
		"Hypotheses in written assessments that failed the checks and were dropped."))
	reg.MustRegister(m.investigations, m.duration, m.evidence, m.eventListFailures, m.eventListTruncations, m.notApplied,
		m.reruns, m.findings, m.logExcerpts,
		m.assessments, m.modelCallDuration, m.tokens, m.hypothesesDropped)
	return m
}

// notes are the things a run saw that only metrics record.
type notes struct {
	notApplied                    string // a reason* constant, or empty
	eventsFailed, eventsTruncated bool
	rerun                         bool // the investigation replaced an earlier one
}

// written records one investigation whose result was stored. The
// investigations counter moves last, so whoever sees it sees the rest.
func (m *Metrics) written(inv *v1alpha1.Investigation, n notes, took time.Duration) {
	m.duration.Observe(took.Seconds())
	for _, r := range inv.Evidence {
		m.evidence.WithLabelValues(r.Source, r.State).Inc()
	}
	if n.notApplied != "" {
		m.notApplied.WithLabelValues(n.notApplied).Inc()
	}
	if n.eventsFailed {
		m.eventListFailures.Inc()
	}
	if n.eventsTruncated {
		m.eventListTruncations.Inc()
	}
	// Triage records are not counted with the playbook's evidence.
	if t := inv.Triage; t != nil {
		for _, f := range t.Findings {
			m.findings.WithLabelValues(string(f.Kind)).Inc()
		}
		for _, l := range t.Logs {
			m.logExcerpts.WithLabelValues(l.State).Inc()
		}
	}
	if n.rerun {
		m.reruns.WithLabelValues(rerunStarted).Inc()
	}
	m.investigations.WithLabelValues(string(inv.Outcome)).Inc()
}

// rerunRefused records a request for another investigation that was not
// honoured: result is rerunLimit or rerunInvalid.
func (m *Metrics) rerunRefused(result string) {
	m.reruns.WithLabelValues(result).Inc()
}

// adviceWritten records one assessment whose result was stored.
func (m *Metrics) adviceWritten(a *v1alpha1.Advice) {
	m.hypothesesDropped.Add(float64(a.Dropped))
	m.assessments.WithLabelValues(string(a.State)).Inc()
}

// modelCalled records the duration of one model call, whatever its result.
func (m *Metrics) modelCalled(step string, took time.Duration) {
	m.modelCallDuration.WithLabelValues(step).Observe(took.Seconds())
}

// usage records the token counts the model server reported for one call.
func (m *Metrics) usage(step string, prompt, completion int) {
	m.tokens.WithLabelValues(step, "prompt").Add(float64(max(prompt, 0)))
	m.tokens.WithLabelValues(step, "completion").Add(float64(max(completion, 0)))
}
