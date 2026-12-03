package receiver

import "github.com/prometheus/client_golang/prometheus"

// Metrics counts what the receiver does with deliveries. All counters count
// alerts, not requests.
type Metrics struct {
	received  prometheus.Counter
	stored    prometheus.Counter
	skipped   *prometheus.CounterVec
	dropped   prometheus.Counter
	truncated prometheus.Counter
	// truncatedValues counts alert names and stored label values cut to
	// v1alpha1.MaxTextLength bytes.
	truncatedValues prometheus.Counter
	writeFailures   prometheus.Counter
	limitRefusals   prometheus.Counter
}

// NewMetrics creates the counters and registers them with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	counter := func(name, help string) prometheus.Counter {
		return prometheus.NewCounter(prometheus.CounterOpts{Namespace: "olorin", Subsystem: "receiver", Name: name, Help: help})
	}
	m := &Metrics{
		received:  counter("alerts_received_total", "Alerts present in accepted webhook bodies."),
		stored:    counter("alerts_stored_total", "Alerts written to an Incident (created or updated, or already up to date)."),
		dropped:   counter("alerts_dropped_total", "Alerts beyond the per-request limit, not processed."),
		truncated: counter("alerts_truncated_total", "Alerts Grafana reported as cut from the payload (truncatedAlerts)."),
		truncatedValues: counter("values_truncated_total",
			"Alert names and stored label values cut to 256 bytes; the alert is still stored. An alert name counts once for spec.alertName and once for a stored alertname label."),
		writeFailures: counter("write_failures_total", "Alerts whose Incident could not be written."),
		limitRefusals: counter("open_incident_limit_refusals_total", "New firing incidents refused because maxOpenIncidents was reached."),
		skipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "olorin", Subsystem: "receiver", Name: "alerts_skipped_total",
			Help: "Alerts skipped as invalid, by reason.",
		}, []string{"reason"}),
	}
	reg.MustRegister(m.received, m.stored, m.skipped, m.dropped, m.truncated, m.truncatedValues, m.writeFailures, m.limitRefusals)
	return m
}
