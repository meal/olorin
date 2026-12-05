package kube

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/testenv"
)

var (
	t0  = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	win = evidence.Window{Start: t0.Add(-15 * time.Minute), End: t0}
)

// setup returns the test's rest config, a client, and a fresh namespace.
func setup(t *testing.T) (*rest.Config, client.WithWatch, string) {
	t.Helper()
	_, cfg, c := testenv.Start(t)
	w, err := client.NewWithWatch(cfg, client.Options{Scheme: c.Scheme()}) // interceptor.NewClient wants a WithWatch
	if err != nil {
		t.Fatal(err)
	}
	return cfg, w, testenv.Namespace(t, c)
}

func target(ns string) evidence.Target {
	return evidence.Target{Namespace: ns, Service: "demo-worker", Deployment: "demo-worker"}
}

func source(r client.Reader) *Source { return &Source{Reader: r, Now: func() time.Time { return t0 }} }

// createDeployment creates a Deployment and sets its status, as no
// Deployment controller runs in envtest.
func createDeployment(t *testing.T, c client.Client, ns, name string, replicas int32, status appsv1.DeploymentStatus) {
	t.Helper()
	labels := map[string]string{"app": name}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "w", Image: "example.invalid/w:1"}}},
			},
		},
	}
	ctx := context.Background()
	if err := c.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	d.Status = status
	if err := c.Status().Update(ctx, d); err != nil {
		t.Fatal(err)
	}
}

func TestReads(t *testing.T) {
	_, c, ns := setup(t)
	createDeployment(t, c, ns, "demo-worker", 5, appsv1.DeploymentStatus{
		Replicas: 5, ReadyReplicas: 2, UpdatedReplicas: 4, UnavailableReplicas: 3, AvailableReplicas: 2,
	})
	cases := []struct {
		read string
		want float64
	}{
		{"deployment.readyReplicas", 2},
		{"deployment.desiredReplicas", 5},
		{"deployment.updatedReplicas", 4},
		{"deployment.unavailableReplicas", 3},
	}
	for _, tc := range cases {
		t.Run(tc.read, func(t *testing.T) {
			q := evidence.Query{ID: "worker.x", Unit: "pods", Source: evidence.SourceKubernetes, Read: tc.read}
			got := source(c).Collect(t.Context(), q, target(ns), win)
			want := evidence.Evidence{
				Source: "kubernetes", QueryID: "worker.x", Unit: "pods", Start: win.Start, End: win.End,
				ObservedAt: t0, Value: tc.want, State: evidence.StateAvailable,
				Link: "kubernetes:deployments/" + ns + "/demo-worker",
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestZeroStatusIsAvailable(t *testing.T) {
	_, c, ns := setup(t)
	createDeployment(t, c, ns, "demo-worker", 3, appsv1.DeploymentStatus{Replicas: 3, UnavailableReplicas: 3})
	q := evidence.Query{ID: "worker.ready", Source: evidence.SourceKubernetes, Read: "deployment.readyReplicas"}
	got := source(c).Collect(t.Context(), q, target(ns), win)
	if got.State != evidence.StateAvailable || got.Value != 0 || !got.ObservedAt.Equal(t0) {
		t.Fatalf("got %+v, want available 0", got)
	}
}

func TestDeploymentMissing(t *testing.T) {
	_, c, ns := setup(t)
	q := evidence.Query{ID: "worker.ready", Source: evidence.SourceKubernetes, Read: "deployment.readyReplicas"}
	got := source(c).Collect(t.Context(), q, target(ns), win)
	if got.State != evidence.StateMissing || got.ErrorClass != "" || !got.ObservedAt.IsZero() {
		t.Fatalf("got %+v, want missing", got)
	}
	if got.Link != "kubernetes:deployments/"+ns+"/demo-worker" {
		t.Fatalf("link %q", got.Link)
	}
}

func TestForbidden(t *testing.T) {
	cfg, c, ns := setup(t)
	ctx := t.Context()
	createDeployment(t, c, ns, "demo-worker", 1, appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 1})
	const sa = "restricted"
	for _, o := range []client.Object{
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sa}},
		&rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sa},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list"}}},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sa},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: sa},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: sa, Namespace: ns}},
		},
	} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	rc := rest.CopyConfig(cfg)
	rc.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + ns + ":" + sa}
	restricted, err := client.New(rc, client.Options{Scheme: c.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	// Wait until the binding is in effect, so the refusal below is for the
	// missing deployments rule and not for a role the server has not seen yet.
	deadline := time.Now().Add(10 * time.Second)
	for restricted.List(ctx, &corev1.PodList{}, client.InNamespace(ns)) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the role binding never took effect")
		}
		time.Sleep(50 * time.Millisecond)
	}

	q := evidence.Query{ID: "worker.ready", Source: evidence.SourceKubernetes, Read: "deployment.readyReplicas"}
	got := source(restricted).Collect(ctx, q, target(ns), win)
	if got.State != evidence.StateError || got.ErrorClass != evidence.ClassForbidden || !strings.Contains(got.Detail, "forbidden") {
		t.Fatalf("got %+v, want error/forbidden with the API server's message as detail", got)
	}
}

func TestUnreachable(t *testing.T) {
	_, c, ns := setup(t)
	r := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return apierrors.NewServerTimeout(schema.GroupResource{Group: "apps", Resource: "deployments"}, "get", 1)
		},
	})
	q := evidence.Query{ID: "worker.ready", Source: evidence.SourceKubernetes, Read: "deployment.readyReplicas"}
	got := source(r).Collect(t.Context(), q, target(ns), win)
	if got.State != evidence.StateError || got.ErrorClass != evidence.ClassUnreachable || !strings.Contains(got.Detail, "deployments") {
		t.Fatalf("got %+v, want error/unreachable with the error text as detail", got)
	}
}

func TestDeadlineIsTimeout(t *testing.T) {
	_, c, ns := setup(t)
	r := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return context.DeadlineExceeded
		},
	})
	q := evidence.Query{ID: "worker.ready", Source: evidence.SourceKubernetes, Read: "deployment.readyReplicas"}
	got := source(r).Collect(t.Context(), q, target(ns), win)
	if got.State != evidence.StateError || got.ErrorClass != evidence.ClassTimeout || got.Detail == "" {
		t.Fatalf("got %+v, want error/timeout with detail", got)
	}
}

func TestUnknownRead(t *testing.T) {
	_, c, ns := setup(t)
	var gets int
	r := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			gets++
			return cl.Get(ctx, k, o, opts...)
		},
	})
	q := evidence.Query{ID: "worker.x", Source: evidence.SourceKubernetes, Read: "deployment.labels"}
	got := source(r).Collect(t.Context(), q, target(ns), win)
	if got.State != evidence.StateError || got.ErrorClass != evidence.ClassBadQuery || !strings.Contains(got.Detail, "deployment.labels") {
		t.Fatalf("got %+v, want error/bad_query naming the read", got)
	}
	if gets != 0 {
		t.Fatalf("an unknown read called the API %d times", gets)
	}
}

func event(ns, name, kind, objName string) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: ns, Name: name},
		InvolvedObject: corev1.ObjectReference{Kind: kind, Name: objName, Namespace: ns},
		Type:           corev1.EventTypeWarning,
		Reason:         "Reason" + name,
		Message:        "message " + name,
	}
}

func createEvent(t *testing.T, c client.Client, e *corev1.Event) {
	t.Helper()
	if err := c.Create(context.Background(), e); err != nil {
		t.Fatal(err)
	}
}

func TestTimelineFilter(t *testing.T) {
	_, c, ns := setup(t)
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

	dep := event(ns, "dep", "Deployment", "demo-worker")
	dep.LastTimestamp = metav1.NewTime(at(-1))
	rs := event(ns, "rs", "ReplicaSet", "demo-worker-abc")
	rs.FirstTimestamp = metav1.NewTime(at(-10))
	rs.LastTimestamp = metav1.NewTime(at(-7)) // a recurring event is dated at its latest occurrence
	pod := event(ns, "pod", "Pod", "demo-worker-abc-xyz")
	pod.EventTime = metav1.NewMicroTime(at(-5))
	pod.Series = nil
	pod.ReportingController, pod.ReportingInstance, pod.Action = "kubelet", "node-1", "Pulling"
	pod.LastTimestamp = metav1.NewTime(at(-100)) // eventTime wins over an old lastTimestamp
	other := event(ns, "other", "Pod", "other-1")
	other.LastTimestamp = metav1.NewTime(at(-4))
	sibling := event(ns, "sibling", "Deployment", "demo-worker-2")
	sibling.LastTimestamp = metav1.NewTime(at(-3))
	podLike := event(ns, "podlike", "Pod", "demo-worker") // a Pod with the Deployment's own name: not "<name>-…"
	podLike.LastTimestamp = metav1.NewTime(at(-2))
	before := event(ns, "before", "Deployment", "demo-worker")
	before.LastTimestamp = metav1.NewTime(win.Start.Add(-time.Minute))
	after := event(ns, "after", "Deployment", "demo-worker")
	after.LastTimestamp = metav1.NewTime(win.End.Add(time.Minute))
	untimed := event(ns, "untimed", "Deployment", "demo-worker")
	for _, e := range []*corev1.Event{dep, rs, pod, other, sibling, podLike, before, after, untimed} {
		createEvent(t, c, e)
	}

	got, err := source(c).Timeline(t.Context(), target(ns), win)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got {
		names = append(names, e.Object+"|"+e.Reason+"|"+e.Type+"|"+e.Message)
	}
	want := []string{
		"ReplicaSet/demo-worker-abc|Reasonrs|Warning|message rs",
		"Pod/demo-worker-abc-xyz|Reasonpod|Warning|message pod",
		"Deployment/demo-worker|Reasondep|Warning|message dep",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("got %q\nwant %q", names, want)
	}
	if !got[0].Time.Equal(at(-7)) || !got[1].Time.Equal(at(-5)) || !got[2].Time.Equal(at(-1)) {
		t.Fatalf("times %v", []time.Time{got[0].Time, got[1].Time, got[2].Time})
	}
}

// TestEventTimeIsTheLatest: an event is dated at the latest of its times, so
// a recurring one shows when it last happened.
func TestEventTimeIsTheLatest(t *testing.T) {
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	tests := []struct {
		name string
		e    corev1.Event
		want time.Time
	}{
		{"only firstTimestamp", corev1.Event{FirstTimestamp: metav1.NewTime(at(-9))}, at(-9)},
		{"lastTimestamp after firstTimestamp", corev1.Event{FirstTimestamp: metav1.NewTime(at(-9)), LastTimestamp: metav1.NewTime(at(-2))}, at(-2)},
		{"eventTime after an old lastTimestamp", corev1.Event{EventTime: metav1.NewMicroTime(at(-5)), LastTimestamp: metav1.NewTime(at(-100))}, at(-5)},
		{"series.lastObservedTime after eventTime", corev1.Event{
			EventTime: metav1.NewMicroTime(at(-30)),
			Series:    &corev1.EventSeries{Count: 4, LastObservedTime: metav1.NewMicroTime(at(-3))},
		}, at(-3)},
		{"lastTimestamp after eventTime", corev1.Event{EventTime: metav1.NewMicroTime(at(-30)), LastTimestamp: metav1.NewTime(at(-4))}, at(-4)},
		{"none set", corev1.Event{}, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := eventTime(&tt.e); !got.Equal(tt.want) {
				t.Errorf("eventTime = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTimelineBounds(t *testing.T) {
	_, c, ns := setup(t)
	for i := range 15 {
		e := event(ns, "e"+string(rune('a'+i)), "Deployment", "demo-worker")
		e.LastTimestamp = metav1.NewTime(t0.Add(-time.Duration(15-i) * time.Second))
		createEvent(t, c, e)
	}
	got, err := source(c).Timeline(t.Context(), target(ns), win)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 {
		t.Fatalf("got %d events, want 10", len(got))
	}
	// The newest ten are ef..eo (i = 5..14), oldest first.
	for i, e := range got {
		if want := "Reasone" + string(rune('a'+5+i)); e.Reason != want {
			t.Fatalf("event %d: reason %q, want %q", i, e.Reason, want)
		}
	}
}

func TestTimelineMessages(t *testing.T) {
	_, c, ns := setup(t)
	msgs := map[string]string{
		"ctl":   "a\nb\tc",
		"long":  strings.Repeat("x", 5000),
		"multi": strings.Repeat("é", 200),       // 2 bytes each: the 256-byte cut falls on a boundary
		"cut":   "a" + strings.Repeat("€", 200), // 3 bytes each: byte 256 falls inside a rune
		"bad":   "ab\xffc\xc3(d",
		"empty": "",
	}
	i := 0
	for name, m := range msgs {
		e := event(ns, name, "Deployment", "demo-worker")
		e.Message = m
		e.LastTimestamp = metav1.NewTime(t0.Add(-time.Duration(30-i) * time.Second))
		i++
		createEvent(t, c, e)
	}
	got, err := source(c).Timeline(t.Context(), target(ns), win)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]string{}
	for _, e := range got {
		by[strings.TrimPrefix(e.Reason, "Reason")] = e.Message
	}
	if by["ctl"] != "a b c" {
		t.Errorf("ctl: %q", by["ctl"])
	}
	for _, k := range []string{"long", "multi", "cut"} {
		if len(by[k]) > 256 || !utf8.ValidString(by[k]) {
			t.Errorf("%s: %d bytes, valid=%v", k, len(by[k]), utf8.ValidString(by[k]))
		}
	}
	if by["long"] != strings.Repeat("x", 256) {
		t.Errorf("long was not cut to exactly 256 bytes")
	}
	if want := "a" + strings.Repeat("€", 85); by["cut"] != want { // 1 + 85*3 = 256
		t.Errorf("cut: %q", by["cut"])
	}
	if by["bad"] != "abc(d" {
		t.Errorf("bad: %q", by["bad"])
	}
	if v, ok := by["empty"]; !ok || v != "" {
		t.Errorf("empty: %q %v", v, ok)
	}
}

func TestTimelineListFails(t *testing.T) {
	_, c, ns := setup(t)
	e := event(ns, "dep", "Deployment", "demo-worker")
	e.LastTimestamp = metav1.NewTime(t0.Add(-time.Minute))
	createEvent(t, c, e)
	r := interceptor.NewClient(c, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("boom")
		},
	})
	got, err := source(r).Timeline(t.Context(), target(ns), win)
	if err == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want an error and no events", got, err)
	}
}

func TestTimelineFollowsPages(t *testing.T) {
	_, c, ns := setup(t)
	// Events are listed in name order: the target's sort after 450 others.
	for i := range 450 {
		e := event(ns, fmt.Sprintf("a-%03d", i), "Pod", "other-1")
		e.LastTimestamp = metav1.NewTime(t0.Add(-time.Minute))
		createEvent(t, c, e)
	}
	for i, n := range []string{"z-1", "z-2", "z-3"} {
		e := event(ns, n, "Deployment", "demo-worker")
		e.LastTimestamp = metav1.NewTime(t0.Add(-time.Duration(3-i) * time.Second))
		createEvent(t, c, e)
	}
	var mu sync.Mutex
	var lists []client.ListOptions
	r := interceptor.NewClient(c, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			var o client.ListOptions
			o.ApplyOptions(opts)
			mu.Lock()
			lists = append(lists, o)
			mu.Unlock()
			if _, ok := l.(*corev1.EventList); !ok {
				t.Errorf("listed %T, want only events", l)
			}
			return cl.List(ctx, l, opts...)
		},
	})
	got, err := source(r).Timeline(t.Context(), target(ns), win)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Reason != "Reasonz-1" || got[2].Reason != "Reasonz-3" {
		t.Fatalf("got %+v, want the three target events", got)
	}
	if len(lists) != 3 {
		t.Fatalf("%d list calls, want 3", len(lists))
	}
	for _, o := range lists {
		if o.Namespace != ns || o.Limit != 200 {
			t.Fatalf("list %+v, want namespace %q and limit 200", o, ns)
		}
	}
}

func TestTimelinePageCap(t *testing.T) {
	_, c, ns := setup(t)
	for i := range 10 {
		e := event(ns, fmt.Sprintf("e%02d", i), "Deployment", "demo-worker")
		e.LastTimestamp = metav1.NewTime(t0.Add(-time.Duration(30-i) * time.Second))
		createEvent(t, c, e)
	}
	s := source(c)
	s.pageLimit, s.pages = 2, 3
	got, err := s.Timeline(t.Context(), target(ns), win)
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("err = %v, want ErrTruncated", err)
	}
	if len(got) != 6 || got[0].Reason != "Reasone00" || got[5].Reason != "Reasone05" {
		t.Fatalf("got %d events %+v, want the 6 of the first three pages", len(got), got)
	}
	// Exactly as many pages as the cap allows is not truncation.
	s.pages = 5
	if got, err = s.Timeline(t.Context(), target(ns), win); err != nil || len(got) != 10 {
		t.Fatalf("got %d events, %v; want 10, nil", len(got), err)
	}
}

func TestTimelineCleansEveryField(t *testing.T) {
	_, c, ns := setup(t)
	e := event(ns, "dirty", "Pod", "demo-worker-1")
	e.Type = "Warn\ning" + strings.Repeat("t", 100)
	e.Reason = "Bad\u202eReason\n" + strings.Repeat("r", 300)
	e.InvolvedObject.Kind = "Pod"
	e.InvolvedObject.Name = "demo-worker-\u200b\n" + strings.Repeat("n", 400)
	e.LastTimestamp = metav1.NewTime(t0.Add(-time.Minute))
	createEvent(t, c, e)
	got, err := source(c).Timeline(t.Context(), target(ns), win)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
	ev := got[0]
	for _, f := range []struct {
		name, v string
		max     int
	}{{"type", ev.Type, 32}, {"reason", ev.Reason, 128}, {"object", ev.Object, 320}} {
		if len(f.v) > f.max || !utf8.ValidString(f.v) || strings.ContainsFunc(f.v, func(r rune) bool { return !unicode.IsPrint(r) }) {
			t.Errorf("%s not cleaned: %q", f.name, f.v)
		}
	}
	if !strings.HasPrefix(ev.Type, "Warn ing") || !strings.HasPrefix(ev.Reason, "Bad Reason ") ||
		!strings.HasPrefix(ev.Object, "Pod/demo-worker-  ") {
		t.Errorf("unexpected cleaning: %q %q %q", ev.Type, ev.Reason, ev.Object)
	}
}

func TestTimelineBoundsInclusive(t *testing.T) {
	_, c, ns := setup(t)
	for n, at := range map[string]time.Time{"start": win.Start, "end": win.End} {
		e := event(ns, n, "Deployment", "demo-worker")
		e.LastTimestamp = metav1.NewTime(at)
		createEvent(t, c, e)
	}
	got, err := source(c).Timeline(t.Context(), target(ns), win)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v; want both edge events", got, err)
	}
}
