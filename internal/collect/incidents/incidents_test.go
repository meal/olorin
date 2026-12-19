package incidents

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
)

const namespace = "olorin-system"

var (
	t0      = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	win     = evidence.Window{Start: t0.Add(-15 * time.Minute), End: t0}
	started = t0.Add(-5 * time.Minute) // when the incident under investigation started

	earlier   = evidence.Query{ID: "triage.earlier_episodes", Unit: "episodes", Aggregate: "last", Source: evidence.SourceOlorin, Read: evidence.ReadIncidentsEarlierEpisodes}
	elsewhere = evidence.Query{ID: "triage.firing_elsewhere", Unit: "incidents", Aggregate: "last", Source: evidence.SourceOlorin, Read: evidence.ReadIncidentsFiringElsewhere}

	// The target plays no part: the reads are about the Incident.
	target = evidence.Target{Namespace: "demo", Service: "demo-worker", Deployment: "demo-worker"}
)

// incident is the firing Incident under investigation, or another one made
// from it by the changes.
func incident(name string, changes ...func(*v1alpha1.Incident)) *v1alpha1.Incident {
	at := metav1.NewTime(started)
	inc := &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: v1alpha1.IncidentSpec{
			Source: "alertmanager-staging", Cluster: "demo", Environment: "staging",
			AlertName: "HighLatency", Service: "demo-worker", Fingerprint: "abc123",
			StartsAt: at, State: v1alpha1.StateFiring, FirstReceivedAt: at, LastReceivedAt: at,
		},
		Status: v1alpha1.IncidentStatus{Phase: v1alpha1.PhaseFiring},
	}
	for _, change := range changes {
		change(inc)
	}
	return inc
}

func current() *v1alpha1.Incident { return incident("inc-current") }

// Changes to an incident.
func startsAt(at time.Time) func(*v1alpha1.Incident) {
	return func(i *v1alpha1.Incident) { i.Spec.StartsAt = metav1.NewTime(at) }
}

func fingerprint(fp string) func(*v1alpha1.Incident) {
	return func(i *v1alpha1.Incident) { i.Spec.Fingerprint = fp }
}

func resolved(i *v1alpha1.Incident) {
	ends := metav1.NewTime(started.Add(time.Minute))
	i.Spec.State, i.Spec.EndsAt, i.Status.Phase = v1alpha1.StateResolved, &ends, v1alpha1.PhaseResolved
}

// superseded sets what the lifecycle controller writes for an episode that a
// later one replaced: the condition, and the phase that follows from it.
func superseded(i *v1alpha1.Incident) {
	i.Status.Phase = v1alpha1.PhaseSuperseded
	i.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionTrue,
		Reason: "LaterEpisode", LastTransitionTime: metav1.NewTime(started),
	}}
}

func notSuperseded(i *v1alpha1.Incident) {
	i.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionFalse,
		Reason: "NoLaterEpisode", LastTransitionTime: metav1.NewTime(started),
	}}
}

func otherNamespace(i *v1alpha1.Incident) { i.Namespace = "another-team" }

// store is a fake API server client holding the incidents.
func store(t *testing.T, funcs interceptor.Funcs, incidents ...*v1alpha1.Incident) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(funcs)
	for _, inc := range incidents {
		b = b.WithObjects(inc)
	}
	return b.Build()
}

// source investigates current() over a store that holds it and the others.
func source(t *testing.T, others ...*v1alpha1.Incident) *Source {
	t.Helper()
	inc := current()
	return &Source{
		Reader:   store(t, interceptor.Funcs{}, append([]*v1alpha1.Incident{inc}, others...)...),
		Incident: inc,
		Now:      func() time.Time { return t0 },
	}
}

// measured is the record of a count.
func measured(q evidence.Query, n float64) evidence.Evidence {
	return evidence.Evidence{
		Source: "olorin", QueryID: q.ID, Unit: q.Unit, Start: win.Start, End: win.End,
		ObservedAt: t0, Value: n, State: evidence.StateAvailable, Link: "olorin:incidents",
	}
}

func expect(t *testing.T, got, want evidence.Evidence) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

// TestTheStoreKeepsStatus guards the tests below: they rely on the fake
// client storing the status an object is seeded with.
func TestTheStoreKeepsStatus(t *testing.T) {
	c := store(t, interceptor.Funcs{}, incident("inc-old", superseded))
	var got v1alpha1.Incident
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: "inc-old"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseSuperseded || len(got.Status.Conditions) != 1 {
		t.Fatalf("the seeded status was not kept: %+v", got.Status)
	}
}

// TestEarlierEpisodes: each case holds the Incident itself and one other that
// differs from a counted earlier episode in exactly one way.
func TestEarlierEpisodes(t *testing.T) {
	before := startsAt(started.Add(-time.Hour))
	for _, tc := range []struct {
		name  string
		other []func(*v1alpha1.Incident) // changes on top of "started an hour earlier"
		want  float64
	}{
		{"an earlier episode", nil, 1},
		{"earlier by a second", []func(*v1alpha1.Incident){startsAt(started.Add(-time.Second))}, 1},
		{"earlier and resolved", []func(*v1alpha1.Incident){resolved}, 1},
		{"earlier and superseded", []func(*v1alpha1.Incident){superseded}, 1},
		{"earlier, under another fingerprint", []func(*v1alpha1.Incident){fingerprint("zzz999")}, 1},

		{"the same alert on another source", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.Source = "grafana-staging" }}, 0},
		{"another alert", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.AlertName = "HighErrorRate" }}, 0},
		{"an alert name that differs only in case", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.AlertName = "highlatency" }}, 0},
		{"another service", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.Service = "demo-api" }}, 0},
		{"a later episode", []func(*v1alpha1.Incident){startsAt(started.Add(time.Hour))}, 0},
		{"later by a second", []func(*v1alpha1.Incident){startsAt(started.Add(time.Second))}, 0},
		{"an episode with the same start", []func(*v1alpha1.Incident){startsAt(started)}, 0},
		{"an earlier episode in another namespace", []func(*v1alpha1.Incident){otherNamespace}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := incident("inc-other", append([]func(*v1alpha1.Incident){before}, tc.other...)...)
			got := source(t, other).Collect(t.Context(), earlier, target, win)
			expect(t, got, measured(earlier, tc.want))
		})
	}
}

// TestFiringElsewhere: each case holds the Incident itself and one other that
// differs from a counted one (firing, same cluster and environment, another
// fingerprint) in exactly one way.
func TestFiringElsewhere(t *testing.T) {
	another := fingerprint("zzz999")
	for _, tc := range []struct {
		name  string
		other []func(*v1alpha1.Incident) // changes on top of "another fingerprint"
		want  float64
	}{
		{"another alert series firing", nil, 1},
		{"firing, marked not superseded", []func(*v1alpha1.Incident){notSuperseded}, 1},
		{"firing on another source", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.Source = "grafana-staging" }}, 1},
		{"another alert firing", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.AlertName = "HighErrorRate" }}, 1},
		{"another service firing", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.Service = "demo-api" }}, 1},
		{"firing since earlier", []func(*v1alpha1.Incident){startsAt(started.Add(-time.Hour))}, 1},
		{"firing since later", []func(*v1alpha1.Incident){startsAt(started.Add(time.Minute))}, 1},

		{"resolved", []func(*v1alpha1.Incident){resolved}, 0},
		{"superseded", []func(*v1alpha1.Incident){superseded}, 0},
		{"the same fingerprint", []func(*v1alpha1.Incident){fingerprint("abc123")}, 0},
		{"another cluster", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.Cluster = "prod-eu" }}, 0},
		{"another environment", []func(*v1alpha1.Incident){func(i *v1alpha1.Incident) { i.Spec.Environment = "production" }}, 0},
		{"another namespace", []func(*v1alpha1.Incident){otherNamespace}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := incident("inc-other", append([]func(*v1alpha1.Incident){another}, tc.other...)...)
			got := source(t, other).Collect(t.Context(), elsewhere, target, win)
			expect(t, got, measured(elsewhere, tc.want))
		})
	}
}

// TestCounts: a store with a history. The two reads count different things
// over the same list.
func TestCounts(t *testing.T) {
	hours := func(n int) func(*v1alpha1.Incident) { return startsAt(started.Add(time.Duration(n) * time.Hour)) }
	api := func(i *v1alpha1.Incident) {
		i.Spec.AlertName, i.Spec.Service, i.Spec.Fingerprint = "HighErrorRate", "demo-api", "api111"
	}
	s := source(t,
		incident("inc-a", hours(-72), resolved),                                                  // earlier episode
		incident("inc-b", hours(-48), resolved),                                                  // earlier episode
		incident("inc-c", hours(-1), superseded),                                                 // earlier episode; not firing elsewhere
		incident("inc-d", hours(-24), fingerprint("def456")),                                     // earlier episode of another series, still firing: both
		incident("inc-e", api),                                                                   // firing elsewhere
		incident("inc-f", api, hours(-2), resolved),                                              // neither
		incident("inc-g", api, fingerprint("api222"), hours(1)),                                  // firing elsewhere
		incident("inc-h", api, otherNamespace),                                                   // not the operator's
		incident("inc-i", api, func(i *v1alpha1.Incident) { i.Spec.Environment = "production" }), // neither
	)
	expect(t, s.Collect(t.Context(), earlier, target, win), measured(earlier, 4))
	expect(t, s.Collect(t.Context(), elsewhere, target, win), measured(elsewhere, 3))
}

// TestZeroIsAvailable: an empty history is a measurement, not an absence.
func TestZeroIsAvailable(t *testing.T) {
	s := source(t)
	for _, q := range []evidence.Query{earlier, elsewhere} {
		got := s.Collect(t.Context(), q, target, win)
		if got.State != evidence.StateAvailable || got.Value != 0 || !got.ObservedAt.Equal(t0) {
			t.Errorf("%s: got %+v, want available 0", q.Read, got)
		}
		expect(t, got, measured(q, 0))
	}

	// Not even the Incident itself is stored: still a count of zero.
	empty := &Source{Reader: store(t, interceptor.Funcs{}), Incident: current(), Now: func() time.Time { return t0 }}
	for _, q := range []evidence.Query{earlier, elsewhere} {
		expect(t, empty.Collect(t.Context(), q, target, win), measured(q, 0))
	}
}

// TestNeverCountsItself: the object with the Incident's name is skipped even
// when the copy in hand and the stored one disagree, so that neither rule
// has to exclude it by accident of its fields.
func TestNeverCountsItself(t *testing.T) {
	storedCopy := incident("inc-current", startsAt(started.Add(-time.Hour)), fingerprint("zzz999"))
	s := &Source{
		Reader:   store(t, interceptor.Funcs{}, storedCopy),
		Incident: current(),
		Now:      func() time.Time { return t0 },
	}
	for _, q := range []evidence.Query{earlier, elsewhere} {
		expect(t, s.Collect(t.Context(), q, target, win), measured(q, 0))
	}
}

// TestListsOnlyItsNamespace: one list per read, of Incidents, in the
// Incident's namespace and with no selector (labels are mutable; the spec
// decides).
func TestListsOnlyItsNamespace(t *testing.T) {
	for _, q := range []evidence.Query{earlier, elsewhere} {
		var lists []client.ListOptions
		inc := current()
		c := store(t, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.IncidentList); !ok {
					t.Errorf("listed %T, want Incidents", list)
				}
				var o client.ListOptions
				o.ApplyOptions(opts)
				lists = append(lists, o)
				return c.List(ctx, list, opts...)
			},
		}, inc)
		s := &Source{Reader: c, Incident: inc, Now: func() time.Time { return t0 }}
		expect(t, s.Collect(t.Context(), q, target, win), measured(q, 0))
		if len(lists) != 1 {
			t.Fatalf("%s: %d lists, want 1", q.Read, len(lists))
		}
		if o := lists[0]; o.Namespace != namespace || o.LabelSelector != nil || o.FieldSelector != nil {
			t.Fatalf("%s: listed with %+v, want only namespace %s", q.Read, o, namespace)
		}
	}
}

// timeoutError is what the transport returns when the API server does not
// answer in time.
type timeoutError struct{}

func (timeoutError) Error() string   { return "net/http: request canceled (Client.Timeout exceeded)" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestListFailures(t *testing.T) {
	incidents := schema.GroupResource{Group: "olorin.io", Resource: "incidents"}
	for _, tc := range []struct {
		name  string
		err   error
		class string
	}{
		{"forbidden", apierrors.NewForbidden(incidents, "", errors.New("the role does not allow it")), evidence.ClassForbidden},
		{"unauthorized", apierrors.NewUnauthorized("the token has expired"), evidence.ClassForbidden},
		{"deadline exceeded", context.DeadlineExceeded, evidence.ClassTimeout},
		{"wrapped deadline", errors.Join(errors.New("list incidents"), context.DeadlineExceeded), evidence.ClassTimeout},
		{"cancelled", context.Canceled, evidence.ClassTimeout},
		{"transport timeout", timeoutError{}, evidence.ClassTimeout},
		{"connection refused", errors.New("dial tcp 10.0.0.1:443: connect: connection refused"), evidence.ClassUnreachable},
		{"server error", apierrors.NewInternalError(errors.New("etcd is unhappy")), evidence.ClassUnreachable},
		{"kind not served", apierrors.NewNotFound(incidents, ""), evidence.ClassUnreachable},
	} {
		for _, q := range []evidence.Query{earlier, elsewhere} {
			t.Run(tc.name+"/"+q.Read, func(t *testing.T) {
				inc := current()
				c := store(t, interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return tc.err },
				}, inc, incident("inc-other", fingerprint("zzz999"), startsAt(started.Add(-time.Hour))))
				got := (&Source{Reader: c, Incident: inc, Now: func() time.Time { return t0 }}).Collect(t.Context(), q, target, win)
				want := evidence.Evidence{
					Source: "olorin", QueryID: q.ID, Unit: q.Unit, Start: win.Start, End: win.End,
					State: evidence.StateError, ErrorClass: tc.class, Detail: tc.err.Error(), Link: "olorin:incidents",
				}
				expect(t, got, want)
				if !evidence.IsClass(got.ErrorClass) {
					t.Errorf("class %q is not one the record may store", got.ErrorClass)
				}
			})
		}
	}
}

// TestDeadlinePassed: whatever the client makes of it, a list that fails
// after the read's deadline is a timeout.
func TestDeadlinePassed(t *testing.T) {
	inc := current()
	c := store(t, interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			<-ctx.Done()
			return errors.New("client rate limiter Wait returned an error: context deadline exceeded")
		},
	}, inc)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	got := (&Source{Reader: c, Incident: inc}).Collect(ctx, earlier, target, win)
	if got.State != evidence.StateError || got.ErrorClass != evidence.ClassTimeout || !got.ObservedAt.IsZero() {
		t.Fatalf("got %+v, want a timeout", got)
	}
	if !strings.Contains(got.Detail, "rate limiter") {
		t.Fatalf("detail %q does not carry the error text", got.Detail)
	}
}

func TestUnknownRead(t *testing.T) {
	inc := current()
	listed := false
	c := store(t, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			listed = true
			return nil
		},
	}, inc)
	for _, read := range []string{"", "incidents.all", "incidents.EarlierEpisodes", evidence.ReadDeploymentReady, evidence.ReadPodsRestarts} {
		q := evidence.Query{ID: "triage.other", Unit: "incidents", Source: evidence.SourceOlorin, Read: read}
		got := (&Source{Reader: c, Incident: inc, Now: func() time.Time { return t0 }}).Collect(t.Context(), q, target, win)
		if got.State != evidence.StateError || got.ErrorClass != evidence.ClassBadQuery || got.Detail == "" {
			t.Errorf("read %q: got %+v, want bad_query", read, got)
		}
		if got.Source != "olorin" || got.QueryID != "triage.other" || got.Unit != "incidents" ||
			!got.Start.Equal(win.Start) || !got.End.Equal(win.End) || got.Link != "olorin:incidents" || !got.ObservedAt.IsZero() {
			t.Errorf("read %q: record not filled: %+v", read, got)
		}
	}
	if listed {
		t.Error("an unknown read listed the incidents")
	}
}

// TestNotSetUp: a Source without a reader or an Incident answers like a
// source that is not configured. An Incident without a namespace is not
// listed either: the list would span every namespace.
func TestNotSetUp(t *testing.T) {
	listed := false
	c := store(t, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			listed = true
			return nil
		},
	}, current(), incident("inc-other", fingerprint("zzz999"), startsAt(started.Add(-time.Hour))))
	for name, s := range map[string]*Source{
		"no reader":    {Incident: current()},
		"no incident":  {Reader: c},
		"no namespace": {Reader: c, Incident: incident("inc-current", func(i *v1alpha1.Incident) { i.Namespace = "" })},
	} {
		for _, q := range []evidence.Query{earlier, elsewhere} {
			got := s.Collect(t.Context(), q, target, win)
			want := evidence.Evidence{
				Source: "olorin", QueryID: q.ID, Unit: q.Unit, Start: win.Start, End: win.End,
				State: evidence.StateError, ErrorClass: evidence.ClassSourceDisabled, Detail: got.Detail, Link: "olorin:incidents",
			}
			if got.Detail == "" {
				t.Errorf("%s: no detail for the log", name)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s, %s: got %+v\nwant %+v", name, q.Read, got, want)
			}
		}
	}
	if listed {
		t.Error("a source that is not set up listed incidents")
	}
}

// TestDefaultClock: without Now the observation time is the wall clock's.
func TestDefaultClock(t *testing.T) {
	inc := current()
	s := &Source{Reader: store(t, interceptor.Funcs{}, inc), Incident: inc}
	before := time.Now()
	got := s.Collect(t.Context(), elsewhere, target, win)
	after := time.Now()
	if got.State != evidence.StateAvailable || got.ObservedAt.Before(before) || got.ObservedAt.After(after) {
		t.Fatalf("observed at %v, want between %v and %v (%+v)", got.ObservedAt, before, after, got)
	}
}

// TestLeavesTheIncidentAlone: the Incident in hand is the controller's
// object; a read does not touch it.
func TestLeavesTheIncidentAlone(t *testing.T) {
	inc, same := current(), current()
	s := &Source{Reader: store(t, interceptor.Funcs{}, inc.DeepCopy()), Incident: inc, Now: func() time.Time { return t0 }}
	s.Collect(t.Context(), earlier, target, win)
	s.Collect(t.Context(), elsewhere, target, win)
	if !reflect.DeepEqual(inc, same) {
		t.Fatalf("the Incident changed:\ngot  %+v\nwant %+v", inc, same)
	}
}
