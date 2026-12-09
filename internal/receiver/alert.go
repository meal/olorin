package receiver

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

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
	reasonMalformed      = "malformed"
)

// skipReasons lists every skip reason, in the order the summary log shows them.
var skipReasons = []string{reasonMalformed, reasonMissingField, reasonBadStatus,
	reasonBadStartsAt, reasonUnknownService, reasonBadLabelValue}

// payload is the part of a webhook body the receiver reads; Grafana and
// Alertmanager send the same fields. Everything
// else, including annotations, values and URLs, is ignored and never stored.
// Each entry of alerts is decoded on its own, so one malformed entry does not
// fail the others.
type payload struct {
	Alerts          []json.RawMessage `json:"alerts"`
	TruncatedAlerts int               `json:"truncatedAlerts"`
}

// errNotPayload means the body is not a JSON object with an alerts array.
var errNotPayload = errors.New("body must be a JSON object with an alerts array")

// decodePayload reads a webhook body. The body must be a JSON object whose
// alerts field is an array; its entries are left undecoded.
func decodePayload(raw []byte) (*payload, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return nil, errNotPayload
	}
	alerts := bytes.TrimSpace(top["alerts"])
	if len(alerts) == 0 || alerts[0] != '[' {
		return nil, errNotPayload
	}
	// Each field is decoded from its exact key: decoding the whole body into
	// the struct would match keys without regard to case, letting a second
	// key such as "Alerts" replace the alerts.
	var p payload
	if err := json.Unmarshal(alerts, &p.Alerts); err != nil {
		return nil, err
	}
	if t, ok := top["truncatedAlerts"]; ok {
		if err := json.Unmarshal(t, &p.TruncatedAlerts); err != nil {
			return nil, err
		}
	}
	return &p, nil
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
	// startsAtMoves is set for senders that may report one episode under an
	// earlier startsAt than before; see Receiver.adopt.
	startsAtMoves bool
}

// bound cuts s to at most v1alpha1.MaxTextLength bytes without splitting a
// UTF-8 sequence, and reports whether it cut anything.
func bound(s string) (string, bool) {
	if len(s) <= v1alpha1.MaxTextLength {
		return s, false
	}
	cut := v1alpha1.MaxTextLength
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// parse validates one alert against its source. It returns a skip reason, or ""
// with the episode when the alert is usable. receivedAt is the receiver clock.
// The alert name and stored label values are free text: only the fingerprint
// must be a valid label value, because it becomes a metadata label. Values
// longer than v1alpha1.MaxTextLength bytes are cut, never rejected; cuts counts
// them.
func (a *alert) parse(src *config.Source, receivedAt time.Time) (ep episode, reason string, cuts int) {
	alertName := a.Labels["alertname"]
	service := a.Labels[src.ServiceLabel]
	if a.Status == "" || a.Fingerprint == "" || alertName == "" || service == "" {
		return episode{}, reasonMissingField, 0
	}
	state := v1alpha1.IncidentState(a.Status)
	if state != v1alpha1.StateFiring && state != v1alpha1.StateResolved {
		return episode{}, reasonBadStatus, 0
	}
	startsAt, err := time.Parse(time.RFC3339Nano, a.StartsAt)
	if err != nil || startsAt.IsZero() {
		return episode{}, reasonBadStartsAt, 0
	}
	if !src.AllowsService(service) {
		return episode{}, reasonUnknownService, 0
	}
	if len(validation.IsValidLabelValue(a.Fingerprint)) > 0 {
		return episode{}, reasonBadLabelValue, 0
	}
	alertName, cut := bound(alertName)
	if cut {
		cuts++
	}
	stored := map[string]v1alpha1.LabelValue{}
	for _, key := range src.StoredLabels {
		value, ok := a.Labels[key]
		if !ok {
			continue
		}
		if value, cut = bound(value); cut {
			cuts++
		}
		stored[key] = v1alpha1.LabelValue(value)
	}

	// Both senders put a zero endsAt on firing alerts; a resolved alert whose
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
		obs:           incident.Observation{State: state, EndsAt: endsAt, ReceivedAt: receivedAt},
		startsAtMoves: src.Type == config.TypeAlertmanager,
	}, "", cuts
}
