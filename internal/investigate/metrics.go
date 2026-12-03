package investigate

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/meal/olorin/api/v1alpha1"
)

// Metrics counts investigations once their result is written.
type Metrics struct {
	investigations       *prometheus.CounterVec
	duration             prometheus.Histogram
	evidence             *prometheus.CounterVec
	eventListFailures    prometheus.Counter
	eventListTruncations prometheus.Counter
	mismatches           prometheus.Counter
}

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
		mismatches: prometheus.NewCounter(opts("target_mismatches_total",
			"Playbooks not applied because their action target is not the configured target of the incident's service.")),
	}
	reg.MustRegister(m.investigations, m.duration, m.evidence, m.eventListFailures, m.eventListTruncations, m.mismatches)
	return m
}

// notes are the things a run saw that only metrics record.
type notes struct {
	mismatch, eventsFailed, eventsTruncated bool
}

// written records one investigation whose result was stored. The
// investigations counter moves last, so whoever sees it sees the rest.
func (m *Metrics) written(inv *v1alpha1.Investigation, n notes, took time.Duration) {
	m.duration.Observe(took.Seconds())
	for _, r := range inv.Evidence {
		m.evidence.WithLabelValues(r.Source, r.State).Inc()
	}
	if n.mismatch {
		m.mismatches.Inc()
	}
	if n.eventsFailed {
		m.eventListFailures.Inc()
	}
	if n.eventsTruncated {
		m.eventListTruncations.Inc()
	}
	m.investigations.WithLabelValues(string(inv.Outcome)).Inc()
}
