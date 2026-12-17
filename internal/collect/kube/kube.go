// Package kube answers catalogue queries from the state of a target workload
// (its Deployment, pods, ReplicaSets, autoscaler and events) and lists the
// Kubernetes events about it. It only ever reads: a get of one Deployment and
// lists of Pods, ReplicaSets, HorizontalPodAutoscalers and Events in the
// target namespace.
package kube

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/internal/evidence"
)

const (
	// listLimit is the page size of every list; maxPages bounds how many
	// pages of one list are followed (2,000 objects).
	listLimit = 200
	maxPages  = 10
	// MaxEvents is the most events Timeline returns.
	MaxEvents = 10
	// MaxMessage is the longest event message, in bytes.
	MaxMessage = 256
	// Caps, in bytes, on the other event fields copied into evidence.
	maxType   = 32
	maxReason = 128
	maxObject = 320
)

// ErrTruncated is returned by Timeline together with the events found when
// the namespace holds more events than Timeline is willing to page through.
var ErrTruncated = errors.New("event list truncated: more events than the page cap allows")

// errMorePages is returned by list when the page cap is reached with pages
// still to come.
var errMorePages = errors.New("more pages than the page cap allows")

// Source reads the workload of a target and events about it.
type Source struct {
	Reader client.Reader    // uncached: straight from the API server
	Now    func() time.Time // nil: time.Now

	// pageLimit and pages override listLimit and maxPages in tests.
	pageLimit int64
	pages     int
}

var _ evidence.LiveSource = (*Source)(nil)

func (s *Source) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Collect answers one read (evidence.KubernetesReads) about the target. The
// Deployment is read first: without it every read is missing. The query's
// aggregate does not apply: there is exactly one current state, observed at
// the time of the read.
func (s *Source) Collect(ctx context.Context, q evidence.Query, t evidence.Target, w evidence.Window) evidence.Evidence {
	ev := evidence.Evidence{
		Source:  evidence.SourceKubernetes,
		QueryID: q.ID,
		Unit:    q.Unit,
		Start:   w.Start,
		End:     w.End,
		Link:    "kubernetes:deployments/" + t.Namespace + "/" + t.Deployment,
	}
	fail := func(class, detail string) evidence.Evidence {
		ev.State, ev.ErrorClass, ev.Detail = evidence.StateError, class, detail
		return ev
	}

	if !evidence.IsKubernetesRead(q.Read) {
		return fail(evidence.ClassBadQuery, "unknown read "+strconv.Quote(q.Read))
	}
	var d appsv1.Deployment
	err := s.Reader.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Deployment}, &d)
	switch {
	case apierrors.IsNotFound(err):
		ev.State = evidence.StateMissing
		return ev
	case err != nil:
		return fail(errorClass(ctx, err), err.Error())
	}
	a, err := s.answer(ctx, q.Read, &d, t, w)
	var f *failure
	switch {
	case errors.As(err, &f):
		return fail(f.class, f.detail)
	case err != nil:
		return fail(errorClass(ctx, err), err.Error())
	case a.missing:
		ev.State = evidence.StateMissing
		return ev
	}
	ev.State, ev.ObservedAt = evidence.StateAvailable, s.now()
	ev.Value, ev.Rows, ev.Truncated = a.value, a.rows, a.truncated
	return ev
}

// deploymentFields maps a Deployment read to the field it names.
var deploymentFields = map[string]func(*appsv1.Deployment) int32{
	evidence.ReadDeploymentReady:       func(d *appsv1.Deployment) int32 { return d.Status.ReadyReplicas },
	evidence.ReadDeploymentUpdated:     func(d *appsv1.Deployment) int32 { return d.Status.UpdatedReplicas },
	evidence.ReadDeploymentUnavailable: func(d *appsv1.Deployment) int32 { return d.Status.UnavailableReplicas },
	evidence.ReadDeploymentDesired: func(d *appsv1.Deployment) int32 {
		if d.Spec.Replicas == nil {
			return 1 // the API server's default
		}
		return *d.Spec.Replicas
	},
}

// errorClass maps a failed read to an error class; the error text goes only
// to Evidence.Detail, for the log.
func errorClass(ctx context.Context, err error) string {
	var ne net.Error
	switch {
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return evidence.ClassForbidden
	case ctx.Err() != nil, errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		(errors.As(err, &ne) && ne.Timeout()):
		return evidence.ClassTimeout
	}
	return evidence.ClassUnreachable
}

// Event is one Kubernetes event about the target.
type Event struct {
	Time                          time.Time
	Type, Object, Reason, Message string // Object is "<Kind>/<name>"
}

// Timeline returns at most 10 events about the target Deployment, or about
// ReplicaSets and Pods named "<deployment>-…", whose time (the latest it
// carries) lies in w (bounds included), oldest first. Text fields have every non-printable rune replaced
// by a space and invalid UTF-8 removed, and are cut to a byte cap (type 32,
// reason 128, object 320, message 256) on a rune boundary.
//
// Events are listed 200 at a time and at most 10 pages (2,000 events) are
// followed. If more remain, the events found so far are returned together
// with ErrTruncated (test with errors.Is). Any other failure returns no events.
func (s *Source) Timeline(ctx context.Context, t evidence.Target, w evidence.Window) ([]Event, error) {
	var out []Event
	err := s.events(ctx, t, w, func(e *corev1.Event, at time.Time) {
		out = append(out, Event{
			Time:    at,
			Type:    clean(e.Type, maxType),
			Object:  clean(e.InvolvedObject.Kind+"/"+e.InvolvedObject.Name, maxObject),
			Reason:  clean(e.Reason, maxReason),
			Message: clean(e.Message, MaxMessage),
		})
	})
	if err != nil && !errors.Is(err, errMorePages) {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b Event) int { return a.Time.Compare(b.Time) })
	out = out[max(0, len(out)-MaxEvents):]
	if err != nil {
		return out, ErrTruncated
	}
	return out, nil
}

// events hands visit every event about the target whose time lies in w
// (bounds included), with that time, in the order the API server lists them.
// It is the one reading of the event list: the timeline and the
// events.byReason table are both made from it. The error is list's.
func (s *Source) events(ctx context.Context, t evidence.Target, w evidence.Window, visit func(e *corev1.Event, at time.Time)) error {
	return list(ctx, s, func(l *corev1.EventList) {
		for i := range l.Items {
			e := &l.Items[i]
			if !about(e.InvolvedObject, t.Deployment) {
				continue
			}
			if at := eventTime(e); inWindow(at, w) {
				visit(e, at)
			}
		}
	}, client.InNamespace(t.Namespace))
}

// list reads the objects of one kind page by page, 200 a page, and hands
// each page to visit. At most 10 pages are followed: when more remain, list
// returns errMorePages after the pages it has visited. Any other error is the
// reader's, and what was visited before it is not the whole list either.
func list[T any, L interface {
	*T
	client.ObjectList
}](ctx context.Context, s *Source, visit func(L), opts ...client.ListOption) error {
	limit, pages := s.pageLimit, s.pages
	if limit <= 0 {
		limit = listLimit
	}
	if pages <= 0 {
		pages = maxPages
	}
	var token string
	for page := 1; ; page++ {
		l := L(new(T))
		if err := s.Reader.List(ctx, l, append(slices.Clone(opts), client.Limit(limit), client.Continue(token))...); err != nil {
			return err
		}
		visit(l)
		if token = l.GetContinue(); token == "" {
			return nil
		}
		if page == pages {
			return errMorePages
		}
	}
}

// inWindow reports whether at is set and lies in w, bounds included.
func inWindow(at time.Time, w evidence.Window) bool {
	return !at.IsZero() && !at.Before(w.Start) && !at.After(w.End)
}

// about reports whether o is the Deployment, or a ReplicaSet or Pod it owns by name.
func about(o corev1.ObjectReference, deployment string) bool {
	switch o.Kind {
	case "Deployment":
		return o.Name == deployment
	case "ReplicaSet", "Pod":
		return strings.HasPrefix(o.Name, deployment+"-")
	}
	return false
}

// eventTime is the latest of eventTime, lastTimestamp, series.lastObservedTime
// and firstTimestamp, so a recurring event is dated at its latest occurrence;
// zero if none is set.
func eventTime(e *corev1.Event) time.Time {
	latest := e.EventTime.Time
	for _, t := range []time.Time{e.LastTimestamp.Time, e.FirstTimestamp.Time} {
		if t.After(latest) {
			latest = t
		}
	}
	if e.Series != nil && e.Series.LastObservedTime.After(latest) {
		latest = e.Series.LastObservedTime.Time
	}
	return latest
}

// Printable removes invalid UTF-8 and replaces every non-printable rune
// (control characters, line separators, bidi overrides, zero-width format
// characters) with a space. Text from outside (events, alerts) is printed
// only through it.
func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(s, ""))
}

// clean makes m Printable and cuts it to max bytes on a rune boundary.
func clean(m string, max int) string {
	m = Printable(m)
	if len(m) <= max {
		return m
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(m[cut]) {
		cut--
	}
	return m[:cut]
}
