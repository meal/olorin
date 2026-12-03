// Package kube answers catalogue queries from a Deployment's state and lists
// the Kubernetes events about it. It only ever reads: a get of one Deployment
// and a list of Events in the target namespace.
package kube

import (
	"context"
	"errors"
	"net"
	"slices"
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
	// listLimit is the page size of the event list; only the first page is read.
	listLimit = 200
	// MaxEvents is the most events Timeline returns.
	MaxEvents = 10
	// MaxMessage is the longest event message, in bytes.
	MaxMessage = 256
)

// Source reads the Deployment of a target and events about it.
type Source struct {
	Reader client.Reader    // uncached: straight from the API server
	Now    func() time.Time // nil: time.Now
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
	fail := func(class string) evidence.Evidence {
		ev.State, ev.ErrorClass = evidence.StateError, class
		return ev
	}

	read, ok := reads[q.Read]
	if !ok {
		return fail(evidence.ClassBadQuery)
	}
	var d appsv1.Deployment
	err := s.Reader.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Deployment}, &d)
	switch {
	case apierrors.IsNotFound(err):
		ev.State = evidence.StateMissing
		return ev
	case err != nil:
		return fail(errorClass(ctx, err))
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

// errorClass maps a failed read to an error class; the error text is dropped.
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
// ReplicaSets and Pods named "<deployment>-…", whose time lies in w, oldest
// first. Messages have control characters replaced by spaces, invalid UTF-8
// removed, and are cut to 256 bytes on a rune boundary.
func (s *Source) Timeline(ctx context.Context, t evidence.Target, w evidence.Window) ([]Event, error) {
	var list corev1.EventList
	if err := s.Reader.List(ctx, &list, client.InNamespace(t.Namespace), client.Limit(listLimit)); err != nil {
		return nil, err
	}
	var out []Event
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
			Type:    e.Type,
			Object:  e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name,
			Reason:  e.Reason,
			Message: cleanMessage(e.Message),
		})
	}
	slices.SortStableFunc(out, func(a, b Event) int { return a.Time.Compare(b.Time) })
	return out[max(0, len(out)-MaxEvents):], nil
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

// eventTime is eventTime, else lastTimestamp, else firstTimestamp; zero if none is set.
func eventTime(e *corev1.Event) time.Time {
	switch {
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	}
	return e.FirstTimestamp.Time
}

// cleanMessage removes invalid UTF-8, replaces control characters with
// spaces and cuts the text to MaxMessage bytes on a rune boundary.
func cleanMessage(m string) string {
	m = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(m, ""))
	if len(m) <= MaxMessage {
		return m
	}
	cut := MaxMessage
	for cut > 0 && !utf8.RuneStart(m[cut]) {
		cut--
	}
	return m[:cut]
}
