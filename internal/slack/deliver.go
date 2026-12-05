package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/investigate"
)

// MaxAge is how recently an investigation must have completed for its
// incident to be posted: older incidents are left out of the channel.
const MaxAge = time.Hour

const (
	// callTimeout bounds one Slack call.
	callTimeout = 10 * time.Second
	// spacing is the least time between two calls to the channel.
	spacing = time.Second
	// minBackoff and maxBackoff bound the wait after a transient failure.
	minBackoff = 5 * time.Second
	maxBackoff = 5 * time.Minute
	// personRetry is the wait after a failure that needs a person: auth,
	// channel and rejected.
	personRetry = 5 * time.Minute
	// probeEvery is the least time between two probes of an old CRD.
	probeEvery = 5 * time.Minute
	// storeTimeout bounds the write of a result Slack has accepted.
	storeTimeout = 5 * time.Second
)

// ErrOldCRD means the API server does not store status.delivery.
var ErrOldCRD = errors.New("status.delivery was not stored: the installed Incident CRD is older than this version; apply the chart's crds/ directory")

// slackTS is the form of a message ts Slack issues.
var slackTS = regexp.MustCompile(`^[0-9]{10}\.[0-9]{6}$`)

// Reconciler posts one Slack message per investigated, firing incident,
// edits it while what it shows changes, closes it once the incident is
// resolved or superseded, and records it in status.delivery, touching no
// other field. It never posts for an incident the API server shows with a
// ts, one this process already posted for, or while the CRD does not store
// status.delivery.
type Reconciler struct {
	// Client reads Incidents from the cache and writes status.delivery.
	Client client.Client
	// APIReader reads around the cache, which may not show this process's
	// latest write yet; nil → the manager's.
	APIReader client.Reader
	// Config supplies the channel; its Slack block is required.
	Config    *config.Config
	Knowledge *investigate.Knowledge
	Slack     *Client
	Now       func() time.Time
	Metrics   *Metrics // nil → unregistered metrics
	// Wait waits d or until ctx ends; nil → a real timer.
	Wait func(ctx context.Context, d time.Duration) error

	once sync.Once

	// kept holds a delivery whose Slack call succeeded and whose write is
	// not confirmed, so that a retry only writes. written holds the record
	// this process last stored for each Incident, so that it can be written
	// back if another writer removes it. posted holds the UID of each
	// Incident this process posted for. refused holds the UID of each
	// Incident whose stored record was refused, so that it is logged once.
	// retryAt holds when a failed Incident may be tried again. All lose
	// their entry when the Incident is gone.
	mu       sync.Mutex
	kept     map[types.NamespacedName]keptDelivery
	written  map[types.NamespacedName]keptDelivery
	posted   map[types.NamespacedName]types.UID
	refused  map[types.NamespacedName]types.UID
	retryAt  map[types.NamespacedName]retry
	probed   bool      // the CRD stores status.delivery
	probeAt  time.Time // no probe before this time
	lastCall time.Time
	// paused is when the channel may be called again after Slack answered
	// rate_limited: the wait holds for every incident, not only the one
	// that received it.
	paused time.Time
}

type keptDelivery struct {
	uid types.UID
	d   v1alpha1.Delivery
}

type retry struct {
	uid types.UID
	at  time.Time
}

// SetupWithManager runs the controller on every Incident event, one at a
// time, so that calls to the channel are spaced.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Config == nil || r.Config.Slack == nil || r.Knowledge == nil || r.Slack == nil {
		return errors.New("delivery controller needs a slack configuration, knowledge and a Slack client")
	}
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	r.once.Do(r.defaults)
	return ctrl.NewControllerManagedBy(mgr).
		Named("delivery").
		For(&v1alpha1.Incident{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

func (r *Reconciler) defaults() {
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Metrics == nil {
		r.Metrics = NewMetrics(prometheus.NewRegistry())
	}
	if r.Wait == nil {
		r.Wait = wait
	}
	r.kept = map[types.NamespacedName]keptDelivery{}
	r.written = map[types.NamespacedName]keptDelivery{}
	r.posted = map[types.NamespacedName]types.UID{}
	r.refused = map[types.NamespacedName]types.UID{}
	r.retryAt = map[types.NamespacedName]retry{}
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Reconcile writes a delivery kept from an earlier attempt whose write
// failed, or posts, edits or closes the incident's message.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.once.Do(r.defaults)
	key := req.NamespacedName
	var inc v1alpha1.Incident
	if err := r.Client.Get(ctx, key, &inc); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if d, ok := r.keptFor(key, inc.UID); ok {
		return r.store(ctx, key, inc.UID, d)
	}
	if inc.Status.Delivery == nil {
		if d, ok := r.writtenFor(key, inc.UID); ok {
			return r.restore(ctx, key, inc.UID, d)
		}
	}
	if inc.Status.Investigation == nil {
		return ctrl.Result{}, nil
	}
	if d := inc.Status.Delivery; d != nil && d.TS != "" {
		return r.update(ctx, key, &inc)
	}
	return r.post(ctx, key, &inc)
}

// postable reports whether inc is due its first message: firing, with an
// investigation completed less than MaxAge ago.
func (r *Reconciler) postable(inc *v1alpha1.Incident) bool {
	inv := inc.Status.Investigation
	return inv != nil && inc.Status.Phase == v1alpha1.PhaseFiring && r.Now().Sub(inv.CompletedAt.Time) < MaxAge
}

// post posts the incident's message and stores its ts.
func (r *Reconciler) post(ctx context.Context, key types.NamespacedName, inc *v1alpha1.Incident) (ctrl.Result, error) {
	if !r.postable(inc) || r.hasPosted(key, inc.UID) {
		return ctrl.Result{}, nil
	}
	if wait := r.retryIn(key, inc.UID); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	// The cache may not show the ts just stored; confirm on the server.
	var fresh v1alpha1.Incident
	if err := r.APIReader.Get(ctx, key, &fresh); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fresh.UID != inc.UID || (fresh.Status.Delivery != nil && fresh.Status.Delivery.TS != "") || !r.postable(&fresh) {
		// The cache is behind; its next event brings the incident as stored.
		return ctrl.Result{}, nil
	}
	if err := r.probe(ctx, &fresh); err != nil {
		return ctrl.Result{}, err
	}

	var d v1alpha1.Delivery
	if fresh.Status.Delivery != nil {
		d = *fresh.Status.Delivery
	}
	channel := r.Config.Slack.Channel
	m := r.message(&fresh)
	var ts string
	err := r.call(ctx, func(ctx context.Context) (err error) {
		ts, err = r.Slack.Post(ctx, channel, m)
		return err
	})
	if err != nil {
		return r.failed(ctx, key, &fresh, d, err)
	}
	r.markPosted(key, fresh.UID)
	r.Metrics.posted()
	ctrl.LoggerFrom(ctx).Info("message posted", "ts", ts)
	d = v1alpha1.Delivery{Channel: channel, TS: ts, Hash: m.Hash()}
	r.succeeded(key, fresh.UID, &d)
	return r.storeAccepted(ctx, key, fresh.UID, d)
}

// update edits the incident's message when what it shows changed, and
// closes it once the incident is resolved or superseded: an edit, then a
// reply in its thread.
func (r *Reconciler) update(ctx context.Context, key types.NamespacedName, inc *v1alpha1.Incident) (ctrl.Result, error) {
	stored := *inc.Status.Delivery
	why, err := r.untrusted(ctx, inc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if why != "" {
		if r.note(key, inc.UID) {
			ctrl.LoggerFrom(ctx).Info("delivery refused: "+why, "channel", stored.Channel, "ts", stored.TS)
		}
		return ctrl.Result{}, nil
	}
	if stored.Closed {
		return ctrl.Result{}, nil
	}
	m := r.message(inc)
	hash := m.Hash()
	closing := ClosingReply(inc)
	if hash == stored.Hash && closing == "" {
		return ctrl.Result{}, nil
	}
	if wait := r.retryIn(key, inc.UID); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	// The cache may not show the edit or close just stored; decide from the
	// record on the server.
	var fresh v1alpha1.Incident
	if err := r.APIReader.Get(ctx, key, &fresh); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fresh.UID != inc.UID || fresh.Status.Delivery == nil || fresh.Status.Delivery.Closed ||
		fresh.Status.Delivery.TS != stored.TS || fresh.Status.Delivery.Channel != stored.Channel {
		// The cache is behind; its next event brings the incident as stored.
		return ctrl.Result{}, nil
	}
	inc, stored = &fresh, *fresh.Status.Delivery
	m = r.message(inc)
	hash = m.Hash()
	closing = ClosingReply(inc)
	if hash == stored.Hash && closing == "" {
		return ctrl.Result{}, nil
	}

	log := ctrl.LoggerFrom(ctx)
	d := stored
	// A close always edits first, even when the message is unchanged: the
	// edit is idempotent, and Slack refuses it for a message that is gone or
	// not the bot's own, so no reply follows unless the edit of that ts
	// succeeded in this reconcile.
	if hash != stored.Hash || closing != "" {
		err := r.call(ctx, func(ctx context.Context) error { return r.Slack.Update(ctx, stored.Channel, stored.TS, m) })
		if err != nil {
			return r.failed(ctx, key, inc, d, err)
		}
		r.Metrics.edited()
		log.Info("message edited", "ts", stored.TS)
		d.Hash = hash
		r.succeeded(key, inc.UID, &d)
	}
	if closing != "" {
		err := r.call(ctx, func(ctx context.Context) error { return r.Slack.Reply(ctx, stored.Channel, stored.TS, closing) })
		if err != nil {
			return r.failed(ctx, key, inc, d, err)
		}
		r.Metrics.closed()
		log.Info("message closed", "ts", stored.TS, "phase", inc.Status.Phase)
		d.Closed = true
		r.succeeded(key, inc.UID, &d)
	}
	return r.storeAccepted(ctx, key, inc.UID, d)
}

// untrusted returns why the stored record of inc must not steer a call, or
// "": its channel is not the configured one, its ts is not one Slack
// issues, or another Incident in the namespace holds the same ts.
func (r *Reconciler) untrusted(ctx context.Context, inc *v1alpha1.Incident) (string, error) {
	d := inc.Status.Delivery
	switch {
	case d.Channel != r.Config.Slack.Channel:
		return "the stored channel is not the configured channel", nil
	case !slackTS.MatchString(d.TS):
		return "the stored ts is malformed", nil
	}
	var all v1alpha1.IncidentList
	if err := r.Client.List(ctx, &all, client.InNamespace(inc.Namespace)); err != nil {
		return "", fmt.Errorf("list incidents: %w", err)
	}
	for _, other := range all.Items {
		if other.UID != inc.UID && other.Status.Delivery != nil && other.Status.Delivery.TS == d.TS {
			return "another incident holds the same ts", nil
		}
	}
	return "", nil
}

// message is the incident's message, or the unbuilt one when its brief
// cannot be built or validated.
func (r *Reconciler) message(inc *v1alpha1.Incident) Message {
	b, err := investigate.Brief(inc, r.Knowledge)
	if err == nil {
		err = brief.Validate(b)
	}
	if err != nil {
		return Unbuilt(inc)
	}
	return Render(inc, b)
}

// probe checks, with a server-side dry run, that the API server stores
// status.delivery. A pass is remembered; after a failure it probes again
// no sooner than probeEvery later, and returns ErrOldCRD until then.
func (r *Reconciler) probe(ctx context.Context, inc *v1alpha1.Incident) error {
	r.mu.Lock()
	probed, at := r.probed, r.probeAt
	r.mu.Unlock()
	if probed {
		return nil
	}
	if r.Now().Before(at) {
		return ErrOldCRD
	}
	channel := r.Config.Slack.Channel
	raw, err := json.Marshal(map[string]any{"status": map[string]any{"delivery": map[string]any{"channel": channel}}})
	if err != nil {
		return err
	}
	// A new object: the answer is decoded into it, and nothing it held
	// before could be taken for a stored field.
	answer := &v1alpha1.Incident{ObjectMeta: metav1.ObjectMeta{Namespace: inc.Namespace, Name: inc.Name}}
	if err := r.Client.Status().Patch(ctx, answer, client.RawPatch(types.MergePatchType, raw), client.DryRunAll); err != nil {
		return fmt.Errorf("probe status.delivery: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if answer.Status.Delivery == nil || answer.Status.Delivery.Channel != channel {
		r.probeAt = r.Now().Add(probeEvery)
		return ErrOldCRD
	}
	r.probed = true
	return nil
}

// call makes one Slack call, at least spacing after the last one began and
// not before a rate_limited pause ends, bounded by callTimeout.
func (r *Reconciler) call(ctx context.Context, fn func(context.Context) error) error {
	r.mu.Lock()
	next := r.paused
	if !r.lastCall.IsZero() && r.lastCall.Add(spacing).After(next) {
		next = r.lastCall.Add(spacing)
	}
	r.mu.Unlock()
	if d := next.Sub(r.Now()); d > 0 {
		if err := r.Wait(ctx, d); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.lastCall = r.Now()
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return fn(ctx)
}

// succeeded marks d delivered now and clears the incident's retry.
func (r *Reconciler) succeeded(key types.NamespacedName, uid types.UID, d *v1alpha1.Delivery) {
	now := metav1.NewTime(r.Now())
	d.State, d.ErrorClass, d.Attempts, d.DeliveredAt = v1alpha1.DeliveryDelivered, "", 0, &now
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.retryAt, key)
	r.kept[key] = keptDelivery{uid: uid, d: *d}
}

// failed records a failed call in d, stores it and requeues the incident
// after the wait of its class. A rate_limited answer pauses the channel for
// that wait. A message found gone is closed: it is never touched again, by
// this process or the next, and no new one is posted.
func (r *Reconciler) failed(ctx context.Context, key types.NamespacedName, inc *v1alpha1.Incident, d v1alpha1.Delivery, err error) (ctrl.Result, error) {
	if ctx.Err() != nil {
		// Shutting down: nothing is known about Slack.
		return ctrl.Result{}, ctx.Err()
	}
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{Class: ClassUnreachable, Detail: detail(err.Error(), "")}
	}
	d.State, d.ErrorClass = v1alpha1.DeliveryFailed, e.Class
	d.Attempts++
	r.Metrics.failed(e.Class)
	delay := retryDelay(e, d.Attempts)
	gone := Gone(err)
	if gone {
		d.Closed, delay = true, 0
	}
	ctrl.LoggerFrom(ctx).Info("Slack call failed", "class", e.Class, "detail", e.Detail, "attempts", d.Attempts,
		"messageGone", gone, "retryAfter", delay)
	r.mu.Lock()
	if !gone {
		r.retryAt[key] = retry{uid: inc.UID, at: r.Now().Add(delay)}
	}
	if e.Class == ClassRateLimited {
		if until := r.Now().Add(delay); until.After(r.paused) {
			r.paused = until
		}
	}
	r.mu.Unlock()
	if _, err := r.store(ctx, key, inc.UID, d); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: delay}, nil
}

// retryDelay is the wait after the attempts-th consecutive failure e. A
// Retry-After is honoured up to maxBackoff: the channel waits it out for
// every incident.
func retryDelay(e *Error, attempts int32) time.Duration {
	switch e.Class {
	case ClassRateLimited:
		return min(max(e.RetryAfter, time.Second), maxBackoff)
	case ClassUnreachable, ClassTimeout:
		d := minBackoff
		for i := int32(1); i < attempts && d < maxBackoff; i++ {
			d *= 2
		}
		return min(d, maxBackoff)
	}
	return personRetry
}

// storeAccepted stores d, the result of calls Slack accepted, even when ctx
// ends meanwhile (the process is stopping): a ts lost here would be posted
// again by the next process.
func (r *Reconciler) storeAccepted(ctx context.Context, key types.NamespacedName, uid types.UID, d v1alpha1.Delivery) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	return r.store(ctx, key, uid, d)
}

// store writes d into status.delivery of the stored Incident uid, touching
// no other field. Once written, d replaces the kept delivery as the record
// this process last stored.
func (r *Reconciler) store(ctx context.Context, key types.NamespacedName, uid types.UID, d v1alpha1.Delivery) (ctrl.Result, error) {
	// The patch is computed against the stored object, so that a field d
	// clears is cleared whatever the cache shows.
	var fresh v1alpha1.Incident
	if err := r.APIReader.Get(ctx, key, &fresh); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fresh.UID != uid {
		r.dropRecords(key)
		return ctrl.Result{}, nil
	}
	base := fresh.DeepCopy()
	fresh.Status.Delivery = &d
	if err := r.Client.Status().Patch(ctx, &fresh, client.MergeFrom(base)); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("write status.delivery: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.kept, key)
	r.written[key] = keptDelivery{uid: uid, d: d}
	return ctrl.Result{}, nil
}

// writtenFor returns the record last stored for key if it belongs to the
// Incident uid.
func (r *Reconciler) writtenFor(key types.NamespacedName, uid types.UID) (v1alpha1.Delivery, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.written[key]
	if !ok || w.uid != uid {
		return v1alpha1.Delivery{}, false
	}
	return w.d, true
}

// restore writes back d, the record this process last stored for the
// Incident uid, when the API server shows none: another writer removed it
// (an operator binary that does not know the field, doing a full status
// update). No call is made to Slack; the write's own event brings the
// incident back with its record.
func (r *Reconciler) restore(ctx context.Context, key types.NamespacedName, uid types.UID, d v1alpha1.Delivery) (ctrl.Result, error) {
	var fresh v1alpha1.Incident
	if err := r.APIReader.Get(ctx, key, &fresh); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(key)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fresh.UID != uid || fresh.Status.Delivery != nil {
		// Another Incident of that name, or the cache is behind.
		return ctrl.Result{}, nil
	}
	ctrl.LoggerFrom(ctx).Info("status.delivery was removed by another writer; writing it back", "ts", d.TS)
	return r.store(ctx, key, uid, d)
}

// keptFor returns the delivery kept for key if it belongs to the Incident
// uid; one kept for an earlier Incident of that name is dropped.
func (r *Reconciler) keptFor(key types.NamespacedName, uid types.UID) (v1alpha1.Delivery, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.kept[key]
	if !ok {
		return v1alpha1.Delivery{}, false
	}
	if k.uid != uid {
		delete(r.kept, key)
		return v1alpha1.Delivery{}, false
	}
	return k.d, true
}

// dropRecords drops the records held for an earlier Incident of key's name.
func (r *Reconciler) dropRecords(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.kept, key)
	delete(r.written, key)
}

func (r *Reconciler) markPosted(key types.NamespacedName, uid types.UID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.posted[key] = uid
}

func (r *Reconciler) hasPosted(key types.NamespacedName, uid types.UID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.posted[key] == uid
}

// retryIn returns how long the Incident uid must still wait after its last
// failure, or 0.
func (r *Reconciler) retryIn(key types.NamespacedName, uid types.UID) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.retryAt[key]
	if !ok || at.uid != uid {
		return 0
	}
	return max(at.at.Sub(r.Now()), 0)
}

// note records that the stored record of the Incident uid was refused and
// reports whether that is news.
func (r *Reconciler) note(key types.NamespacedName, uid types.UID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused[key] == uid {
		return false
	}
	r.refused[key] = uid
	return true
}

// forget drops what is held for key: its Incident is gone.
func (r *Reconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.kept, key)
	delete(r.written, key)
	delete(r.posted, key)
	delete(r.refused, key)
	delete(r.retryAt, key)
}
