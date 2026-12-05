package slack

import "github.com/prometheus/client_golang/prometheus"

// Metrics counts Slack calls that succeeded, by kind, and those that failed,
// by error class.
type Metrics struct {
	posts    prometheus.Counter
	edits    prometheus.Counter
	closes   prometheus.Counter
	failures *prometheus.CounterVec
}

// NewMetrics creates the metrics and registers them with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	opts := func(name, help string) prometheus.CounterOpts {
		return prometheus.CounterOpts{Namespace: "olorin", Subsystem: "slack", Name: name, Help: help}
	}
	m := &Metrics{
		posts:  prometheus.NewCounter(opts("posts_total", "Messages posted, one per incident.")),
		edits:  prometheus.NewCounter(opts("edits_total", "Messages edited because what they show changed, closing edits included.")),
		closes: prometheus.NewCounter(opts("closes_total", "Closing replies posted in a message's thread.")),
		failures: prometheus.NewCounterVec(opts("failures_total",
			"Slack calls that failed, by class: unreachable, timeout, rate_limited, auth, channel or rejected."), []string{"class"}),
	}
	reg.MustRegister(m.posts, m.edits, m.closes, m.failures)
	return m
}

func (m *Metrics) posted()             { m.posts.Inc() }
func (m *Metrics) edited()             { m.edits.Inc() }
func (m *Metrics) closed()             { m.closes.Inc() }
func (m *Metrics) failed(class string) { m.failures.WithLabelValues(class).Inc() }
