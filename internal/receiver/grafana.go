package receiver

import (
	"time"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Skip reasons, used as the value of the skipped-alerts metric label.
const (
	reasonMissingField   = "missing_field"
	reasonBadStartsAt    = "bad_starts_at"
	reasonBadStatus      = "bad_status"
	reasonUnknownService = "unknown_service"
	reasonBadLabelValue  = "bad_label_value"
)

// payload is the part of a Grafana webhook body the receiver reads. Everything
// else, including annotations, values and URLs, is ignored and never stored.
type payload struct {
	Alerts          []alert `json:"alerts"`
	TruncatedAlerts int     `json:"truncatedAlerts"`
}

type alert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	StartsAt    string            `json:"startsAt"`
	EndsAt      string            `json:"endsAt"`
	Fingerprint string            `json:"fingerprint"`
}

// episode is one validated alert: who it is and what the delivery says.
type episode struct {
	id  incident.Identity
	obs incident.Observation
}

// parse validates one alert against its source. It returns a skip reason, or ""
// with the episode when the alert is usable. receivedAt is the receiver clock.
func (a *alert) parse(src *config.Source, receivedAt time.Time) (episode, string) {
	alertName := a.Labels["alertname"]
	service := a.Labels[src.ServiceLabel]
	if a.Status == "" || a.Fingerprint == "" || alertName == "" || service == "" {
		return episode{}, reasonMissingField
	}
	state := v1alpha1.IncidentState(a.Status)
	if state != v1alpha1.StateFiring && state != v1alpha1.StateResolved {
		return episode{}, reasonBadStatus
	}
	startsAt, err := time.Parse(time.RFC3339Nano, a.StartsAt)
	if err != nil || startsAt.IsZero() {
		return episode{}, reasonBadStartsAt
	}
	if !src.AllowsService(service) {
		return episode{}, reasonUnknownService
	}
	if len(validation.IsValidLabelValue(a.Fingerprint)) > 0 {
		return episode{}, reasonBadLabelValue
	}
	stored := map[string]string{}
	for _, key := range src.StoredLabels {
		value, ok := a.Labels[key]
		if !ok {
			continue
		}
		if len(validation.IsValidLabelValue(value)) > 0 {
			return episode{}, reasonBadLabelValue
		}
		stored[key] = value
	}

	// Grafana sends a zero endsAt on firing alerts; a resolved alert whose
	// endsAt is missing, zero or unreadable is still resolved, with no end.
	var endsAt time.Time
	if state == v1alpha1.StateResolved {
		if t, err := time.Parse(time.RFC3339Nano, a.EndsAt); err == nil && !t.IsZero() {
			endsAt = t
		}
	}
	return episode{
		id: incident.Identity{
			Source:      src.Name,
			Cluster:     src.Cluster,
			Environment: src.Environment,
			AlertName:   alertName,
			Service:     service,
			Fingerprint: a.Fingerprint,
			StartsAt:    startsAt,
			Labels:      stored,
		},
		obs: incident.Observation{State: state, EndsAt: endsAt, ReceivedAt: receivedAt},
	}, ""
}
