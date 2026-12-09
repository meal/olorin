// Package receiver is the HTTP endpoint Grafana and Alertmanager post alerts to. It is the only
// writer of Incident.spec and stores every valid alert before answering 2xx.
package receiver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/incident"
)

const (
	// MaxBodyBytes is the largest request body accepted. It is the only bound
	// on the number of alerts in one request: every alert of an accepted body
	// is processed.
	MaxBodyBytes = 1 << 20
	// ConflictRetries is how often one alert's write is retried, after the
	// first attempt, following a conflict or a vanished object before it
	// counts as failed.
	ConflictRetries = 5

	// maxDetailLogs is how many skipped or cut alerts of one request are
	// logged one by one; the rest appear only in the request's summary line.
	maxDetailLogs = 5

	// maxSuccessors bounds how many resolved incidents of one start are
	// followed to find the one a firing delivery belongs to.
	maxSuccessors = 16

	routePrefix = "/v1/webhooks/"
)

var log = logf.Log.WithName("receiver")

// errLimit marks a create refused because maxOpenIncidents is reached.
var errLimit = errors.New("open incident limit reached")

// Receiver serves POST /v1/webhooks/{type}/{source}, where type is the
// source's configured type: a source answers on no other path.
type Receiver struct {
	Client    client.Client // must not be cache-backed
	Namespace string
	Config    *config.Config
	Now       func() time.Time
	Metrics   *Metrics

	// mu guards locks; locks holds one single-slot lock per source that
	// serializes counting and creating its new firing incidents.
	mu    sync.Mutex
	locks map[string]chan struct{}
}

// ServeHTTP implements http.Handler.
func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	rest, ok := strings.CutPrefix(req.URL.Path, routePrefix)
	typ, name, found := strings.Cut(rest, "/")
	if !ok || !found || name == "" || strings.Contains(name, "/") {
		http.NotFound(w, req)
		return
	}
	src, ok := r.Config.Source(name)
	if !ok || src.Type != typ {
		http.NotFound(w, req)
		return
	}
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !authorized(src, req) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "cannot read request body", http.StatusBadRequest)
		}
		return
	}
	p, err := decodePayload(raw)
	if err != nil {
		http.Error(w, "malformed JSON: "+errNotPayload.Error(), http.StatusBadRequest)
		return
	}

	if err := r.handle(req.Context(), src, p); err != nil {
		http.Error(w, "could not store every alert; send again", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// authorized compares the bearer token with the source's token file, which is
// read on every request so a rotated Secret takes effect at once. A missing,
// unreadable or empty file, or an empty bearer token, never matches.
func authorized(src *config.Source, req *http.Request) bool {
	scheme, presented, ok := strings.Cut(req.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || presented == "" {
		return false
	}
	file, err := os.ReadFile(src.TokenFile)
	if err != nil {
		log.Error(err, "cannot read token file", "source", src.Name)
		return false
	}
	want := strings.TrimSpace(string(file))
	if want == "" {
		log.Info("token file is empty", "source", src.Name)
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(want)) == 1
}

// handle validates and stores every alert of p. It tries all alerts even after
// a failure, and returns an error if any write failed. Its work is bounded:
// once the open-incident limit refused a new firing incident, the request's
// other new firing alerts are refused without another count; skipped and cut
// alerts are logged one by one only up to maxDetailLogs, then summarised; and
// it stops when the request context ends.
func (r *Receiver) handle(ctx context.Context, src *config.Source, p *payload) error {
	m := r.Metrics
	m.received.Add(float64(len(p.Alerts)))
	if p.TruncatedAlerts > 0 {
		m.truncated.Add(float64(p.TruncatedAlerts))
		log.Info("the sender truncated the alert list; the missing alerts are not stored",
			"source", src.Name, "truncatedAlerts", p.TruncatedAlerts)
	}
	alerts := p.Alerts

	receivedAt := r.Now()
	var failed error
	rs := &requestState{}
	skipped := map[string]int{}
	details, cutValues, refused, writeFailures := 0, 0, 0, 0
	for i := range alerts {
		if err := ctx.Err(); err != nil {
			m.writeFailures.Inc()
			writeFailures++
			failed = err
			log.Info("request ended before every alert was processed; the sender sends the group again",
				"source", src.Name, "processed", i, "alerts", len(alerts))
			break
		}
		// A failed decode still fills what it could, which names the alert
		// in the log line.
		var a alert
		var ep episode
		var reason string
		var cuts int
		if err := json.Unmarshal(alerts[i], &a); err != nil {
			reason = reasonMalformed
		} else {
			ep, reason, cuts = a.parse(src, receivedAt)
		}
		if reason != "" {
			m.skipped.WithLabelValues(reason).Inc()
			skipped[reason]++
			if details < maxDetailLogs {
				details++
				alertName, _ := bound(a.Labels["alertname"])
				fingerprint, _ := bound(a.Fingerprint)
				log.Info("skipped alert", "source", src.Name, "reason", reason, "index", i,
					"alertname", alertName, "fingerprint", fingerprint)
			}
			continue
		}
		if cuts > 0 {
			m.truncatedValues.Add(float64(cuts))
			cutValues += cuts
			if details < maxDetailLogs {
				details++
				log.Info("cut long alert name or label values", "source", src.Name,
					"alertname", ep.id.AlertName, "fingerprint", ep.id.Fingerprint, "values", cuts)
			}
		}
		err := r.store(ctx, ep, rs)
		switch {
		case err == nil:
			m.stored.Inc()
		case errors.Is(err, errLimit):
			m.limitRefusals.Inc()
			refused++
			failed = err
		default:
			m.writeFailures.Inc()
			failed = err
			if writeFailures < maxDetailLogs {
				log.Error(err, "could not store alert", "source", src.Name, "fingerprint", ep.id.Fingerprint)
			}
			writeFailures++
		}
	}
	if len(skipped) > 0 || cutValues > 0 || refused > 0 || writeFailures > maxDetailLogs {
		kv := []any{"source", src.Name, "alerts", len(alerts), "cutValues", cutValues,
			"limitRefusals", refused, "writeFailures", writeFailures}
		for _, reason := range skipReasons {
			if n := skipped[reason]; n > 0 {
				kv = append(kv, "skipped_"+reason, n)
			}
		}
		log.Info("delivery summary", kv...)
	}
	return failed
}

// requestState is what one request learned that later alerts of the same
// request reuse.
type requestState struct {
	// limitReached is set once the open-incident limit refused a create.
	limitReached bool
}

// store creates the Incident of an episode, or merges the delivery into the
// existing one. Concurrent deliveries for one episode converge: a lost create
// becomes a merge, and a lost update is read and merged again, up to
// ConflictRetries times after the first attempt.
//
// Every pass starts with an unlocked Get, so repeats and updates of an existing
// incident never wait for a limit check. Creating a new firing incident goes
// through createFiring, whatever happened earlier in the loop.
func (r *Receiver) store(ctx context.Context, ep episode, rs *requestState) error {
	key := client.ObjectKey{
		Namespace: r.Namespace,
		Name:      incident.Name(ep.id.Source, ep.id.Fingerprint, ep.id.StartsAt),
	}
	newIncident := func() *v1alpha1.Incident {
		return &v1alpha1.Incident{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: key.Namespace,
				Name:      key.Name,
				Labels: map[string]string{
					v1alpha1.LabelSource:      ep.id.Source,
					v1alpha1.LabelFingerprint: ep.id.Fingerprint,
					v1alpha1.LabelState:       string(ep.obs.State),
				},
			},
			Spec: incident.New(ep.id, ep.obs),
		}
	}

	var lastErr error
	adoptChecked, openChecked, successors := false, false, 0
	for attempt := 0; attempt <= ConflictRetries; attempt++ {
		var existing v1alpha1.Incident
		err := r.Client.Get(ctx, key, &existing)
		if apierrors.IsNotFound(err) && ep.startsAtMoves && !adoptChecked {
			adoptChecked = true
			later, aerr := r.series(ctx, ep, true)
			if aerr != nil {
				return aerr
			}
			if later != nil {
				// From here on the delivery belongs to that incident, also
				// if it has to be created again after a concurrent delete.
				ep.id.StartsAt = later.Spec.StartsAt.Time
				key.Name = later.Name
				existing, err = *later, nil
			}
		}
		if apierrors.IsNotFound(err) {
			if ep.obs.State == v1alpha1.StateFiring {
				if rs.limitReached {
					return errLimit
				}
				err = r.createFiring(ctx, key, newIncident())
				if errors.Is(err, errLimit) {
					rs.limitReached = true
					return err
				}
			} else {
				err = r.Client.Create(ctx, newIncident())
			}
			if err == nil {
				return nil
			}
			if !errors.Is(err, errExists) && !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("create %s: %w", key.Name, err)
			}
			// Someone else created it first: read it in this same pass, so a
			// lost create does not use up a retry.
			err = r.Client.Get(ctx, key, &existing)
			if apierrors.IsNotFound(err) { // deleted again; start over
				lastErr = err
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("get %s: %w", key.Name, err)
		}

		// Alertmanager can report an alert resolved and later firing again
		// under the same startsAt (it lost its senders for a while). A
		// resolved incident never returns to firing, so the alert continues
		// in a successor: the series' open incident if it has one, otherwise
		// a new one named after the resolved one.
		if ep.startsAtMoves && existing.Spec.State == v1alpha1.StateResolved {
			if !openChecked {
				openChecked = true
				open, oerr := r.series(ctx, ep, false)
				if oerr != nil {
					return oerr
				}
				if open != nil {
					ep.id.StartsAt = open.Spec.StartsAt.Time
					key.Name = open.Name
					existing = *open
				}
			}
			if existing.Spec.State == v1alpha1.StateResolved && ep.obs.State == v1alpha1.StateFiring && successors < maxSuccessors {
				successors++
				adoptChecked = true
				ep.id.StartsAt = existing.Spec.StartsAt.Time
				key.Name = incident.Successor(existing.Name)
				attempt-- // following the chain is not a retry
				continue
			}
		}

		merged, changed := incident.Merge(existing.Spec, ep.obs)
		// A missing or wrong state label is repaired even when the spec is
		// unchanged; it changes in the same write as spec.state.
		if !changed && existing.Labels[v1alpha1.LabelState] == string(merged.State) {
			return nil
		}
		existing.Spec = merged
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		existing.Labels[v1alpha1.LabelState] = string(merged.State)
		err = r.Client.Update(ctx, &existing)
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return fmt.Errorf("update %s: %w", key.Name, err)
		}
		lastErr = err
	}
	return fmt.Errorf("store %s: gave up after %d retries: %w", key.Name, ConflictRetries, lastErr)
}

// series returns the stored incident a delivery belongs to when the incident
// named after its own startsAt is missing or resolved, or nil. Alertmanager
// keeps one alert per label set, and the startsAt it reports for a firing
// alert is not fixed:
//
//   - It moves forward when Alertmanager restarts and hears first from the
//     sender with the later start, and it stays the same across a resolution
//     Alertmanager made up because it lost its senders. Either way, a stored
//     firing incident of the series is the same alert if a delivery for it
//     was received at or after the delivered start: the alert was firing
//     then, so it did not start then. A start after the last delivery is a
//     new episode, as for Grafana.
//   - It moves back when another sender reports an earlier start, as the
//     second Prometheus of a pair does. Alertmanager sends its current state,
//     never an older episode after a newer one, so with startsLater a stored
//     incident that starts later is the same episode, whatever its state.
//
// Of several matches the latest-starting one is returned.
func (r *Receiver) series(ctx context.Context, ep episode, startsLater bool) (*v1alpha1.Incident, error) {
	var list v1alpha1.IncidentList
	if err := r.Client.List(ctx, &list, client.InNamespace(r.Namespace), client.MatchingLabels{
		v1alpha1.LabelSource:      ep.id.Source,
		v1alpha1.LabelFingerprint: ep.id.Fingerprint,
	}); err != nil {
		return nil, fmt.Errorf("list the series of %s: %w", ep.id.Fingerprint, err)
	}
	var found *v1alpha1.Incident
	for i := range list.Items {
		inc := &list.Items[i]
		// Labels are mutable; the spec decides.
		if inc.Spec.Source != ep.id.Source || inc.Spec.Fingerprint != ep.id.Fingerprint {
			continue
		}
		seenFiringSince := inc.Spec.State == v1alpha1.StateFiring && !ep.id.StartsAt.After(inc.Spec.LastReceivedAt.Time)
		sameEpisode := seenFiringSince || (startsLater && inc.Spec.StartsAt.After(ep.id.StartsAt))
		if !sameEpisode {
			continue
		}
		if found == nil || inc.Spec.StartsAt.After(found.Spec.StartsAt.Time) {
			found = inc
		}
	}
	if found != nil {
		log.Info("delivery joins the stored episode of its series", "source", ep.id.Source,
			"fingerprint", ep.id.Fingerprint, "incident", found.Name,
			"startsAt", ep.id.StartsAt.UTC().Format(time.RFC3339), "storedStartsAt", found.Spec.StartsAt.UTC().Format(time.RFC3339))
	}
	return found, nil
}

// errExists means createFiring found the incident already there.
var errExists = errors.New("incident already exists")

// lockFor takes the limit lock of a source, giving up when ctx is done. One
// source cannot stall another. The returned func releases the lock.
func (r *Receiver) lockFor(ctx context.Context, source string) (func(), error) {
	r.mu.Lock()
	if r.locks == nil {
		r.locks = map[string]chan struct{}{}
	}
	slot, ok := r.locks[source]
	if !ok {
		slot = make(chan struct{}, 1)
		r.locks[source] = slot
	}
	r.mu.Unlock()

	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// createFiring creates inc unless it already exists (errExists) or its source
// is at maxOpenIncidents (errLimit). The existence check, the count and the
// create happen under the source's lock, so within a process the limit is
// exact. The count is read from the API server, not from a cache. It lists
// the source's incidents whose state label is not resolved, so resolved
// incidents kept for retention cost nothing while an incident with a missing
// or wrong label still counts (fail closed), and re-checks spec.source and
// spec.state on what it gets, because labels are mutable.
func (r *Receiver) createFiring(ctx context.Context, key client.ObjectKey, inc *v1alpha1.Incident) error {
	source := inc.Spec.Source
	unlock, err := r.lockFor(ctx, source)
	if err != nil {
		return err
	}
	defer unlock()

	var existing v1alpha1.Incident
	switch err := r.Client.Get(ctx, key, &existing); {
	case err == nil:
		return errExists
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("get %s: %w", key.Name, err)
	}

	bySource, err := labels.NewRequirement(v1alpha1.LabelSource, selection.Equals, []string{source})
	if err != nil {
		return fmt.Errorf("count open incidents: %w", err)
	}
	notResolved, err := labels.NewRequirement(v1alpha1.LabelState, selection.NotEquals, []string{string(v1alpha1.StateResolved)})
	if err != nil {
		return fmt.Errorf("count open incidents: %w", err)
	}
	var list v1alpha1.IncidentList
	if err := r.Client.List(ctx, &list, client.InNamespace(r.Namespace),
		client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*bySource, *notResolved)}); err != nil {
		return fmt.Errorf("count open incidents: %w", err)
	}
	open := 0
	for i := range list.Items {
		if list.Items[i].Spec.Source == source && list.Items[i].Spec.State == v1alpha1.StateFiring {
			open++
		}
	}
	if open >= r.Config.MaxOpenIncidents {
		return errLimit
	}
	return r.Client.Create(ctx, inc)
}
