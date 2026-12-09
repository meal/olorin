// Package incident names alert episodes and decides, as a pure function, how
// a delivery changes the stored record. It never touches the cluster.
package incident

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"time"

	"github.com/meal/olorin/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Identity is everything that names an episode, taken from configuration and
// from the alert.
type Identity struct {
	Source, Cluster, Environment, AlertName, Service, Fingerprint string
	StartsAt                                                      time.Time
	Labels                                                        map[string]v1alpha1.LabelValue
}

// Observation is what one delivery says about an episode.
type Observation struct {
	State      v1alpha1.IncidentState
	EndsAt     time.Time // zero when not resolved
	ReceivedAt time.Time
}

// stamp truncates to whole seconds in UTC, the precision the API server keeps.
func stamp(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

// Name returns the object name of an episode: "inc-" and 20 hex characters of
// a SHA-256 over source, fingerprint and the UTC whole-second start.
func Name(source, fingerprint string, startsAt time.Time) string {
	key := source + "\x00" + fingerprint + "\x00" + stamp(startsAt).Format(time.RFC3339)
	return fmt.Sprintf("inc-%x", sha256.Sum256([]byte(key)))[:len("inc-")+20]
}

// Successor returns the object name of the episode that follows the incident
// called name under the same fingerprint and start: the sender reported the
// alert resolved and then firing again without a new startsAt. The name
// depends only on its predecessor's, so concurrent deliveries agree on it.
func Successor(name string) string {
	return fmt.Sprintf("inc-%x", sha256.Sum256([]byte(name+"\x00refire")))[:len("inc-")+20]
}

// New builds the spec for an episode seen for the first time.
func New(id Identity, obs Observation) v1alpha1.IncidentSpec {
	received := metav1.NewTime(stamp(obs.ReceivedAt))
	spec := v1alpha1.IncidentSpec{
		Source:          id.Source,
		Cluster:         id.Cluster,
		Environment:     id.Environment,
		AlertName:       id.AlertName,
		Service:         id.Service,
		Fingerprint:     id.Fingerprint,
		StartsAt:        metav1.NewTime(stamp(id.StartsAt)),
		State:           obs.State,
		FirstReceivedAt: received,
		LastReceivedAt:  received,
	}
	if id.Labels != nil {
		spec.Labels = maps.Clone(id.Labels)
	}
	if obs.State == v1alpha1.StateResolved && !obs.EndsAt.IsZero() {
		ends := metav1.NewTime(stamp(obs.EndsAt))
		spec.EndsAt = &ends
	}
	return spec
}

// Merge applies a delivery to the stored spec. A resolved incident never
// reopens, the first EndsAt is kept, and LastReceivedAt never moves backwards.
// Identity and FirstReceivedAt are never touched. changed reports whether the
// returned spec differs from existing.
func Merge(existing v1alpha1.IncidentSpec, obs Observation) (merged v1alpha1.IncidentSpec, changed bool) {
	merged = *existing.DeepCopy()

	if obs.State == v1alpha1.StateResolved {
		merged.State = v1alpha1.StateResolved
		if merged.EndsAt == nil && !obs.EndsAt.IsZero() {
			ends := metav1.NewTime(stamp(obs.EndsAt))
			merged.EndsAt = &ends
		}
	}
	if received := stamp(obs.ReceivedAt); received.After(merged.LastReceivedAt.Time) {
		merged.LastReceivedAt = metav1.NewTime(received)
	}

	changed = merged.State != existing.State ||
		!merged.LastReceivedAt.Equal(&existing.LastReceivedAt) ||
		(merged.EndsAt == nil) != (existing.EndsAt == nil)
	return merged, changed
}
