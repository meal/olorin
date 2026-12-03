// Package kube answers catalogue queries from a Deployment's state and lists
// the Kubernetes events about it. It only ever reads: a get of one Deployment
// and a list of Events in the target namespace.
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
	// listLimit is the page size of the event list; maxPages bounds how many
	// pages Timeline follows (2,000 events).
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

// Source reads the Deployment of a target and events about it.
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

// Collect reads one number from the target Deployment. The query's aggregate
// does not apply: there is exactly one current value.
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

	read, ok := reads[q.Read]
	if !ok {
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
	ev.State, ev.Value, ev.ObservedAt = evidence.StateAvailable, float64(read(&d)), s.now()
	return ev
}

// reads maps a catalogue read to the Deployment field it names.
var reads = map[string]func(*appsv1.Deployment) int32{
	"deployment.readyReplicas":       func(d *appsv1.Deployment) int32 { return d.Status.ReadyReplicas },
	"deployment.updatedReplicas":     func(d *appsv1.Deployment) int32 { return d.Status.UpdatedReplicas },
	"deployment.unavailableReplicas": func(d *appsv1.Deployment) int32 { return d.Status.UnavailableReplicas },
	"deployment.desiredReplicas": func(d *appsv1.Deployment) int32 {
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
	limit, pages := s.pageLimit, s.pages
	if limit <= 0 {
		limit = listLimit
	}
	if pages <= 0 {
		pages = maxPages
	}
	var out []Event
	var token string
	truncated := false
	for page := 1; ; page++ {
		var list corev1.EventList
		opts := []client.ListOption{client.InNamespace(t.Namespace), client.Limit(limit), client.Continue(token)}
		if err := s.Reader.List(ctx, &list, opts...); err != nil {
			return nil, err
		}
		for i := range list.Items {
			e := &list.Items[i]
			if !about(e.InvolvedObject, t.Deployment) {
				continue
			}
			at := eventTime(e)
			if at.IsZero() || at.Before(w.Start) || at.After(w.End) {
				continue
			}
			out = append(out, Event{
				Time:    at,
				Type:    clean(e.Type, maxType),
				Object:  clean(e.InvolvedObject.Kind+"/"+e.InvolvedObject.Name, maxObject),
				Reason:  clean(e.Reason, maxReason),
				Message: clean(e.Message, MaxMessage),
			})
		}
		token = list.Continue
		if token == "" {
			break
		}
		if page == pages {
			truncated = true
			break
		}
	}
	slices.SortStableFunc(out, func(a, b Event) int { return a.Time.Compare(b.Time) })
	out = out[max(0, len(out)-MaxEvents):]
	if truncated {
		return out, ErrTruncated
	}
	return out, nil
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
