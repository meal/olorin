package v1alpha1_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/testenv"
)

func newIncident(ns, name string) *v1alpha1.Incident {
	at := metav1.NewTime(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	return &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
			Labels: map[string]string{
				v1alpha1.LabelSource:      "grafana-staging",
				v1alpha1.LabelFingerprint: "abc123",
			},
		},
		Spec: v1alpha1.IncidentSpec{
			Source:          "grafana-staging",
			Cluster:         "demo",
			Environment:     "staging",
			AlertName:       "WorkerQueueDepth",
			Service:         "demo-worker",
			Fingerprint:     "abc123",
			StartsAt:        at,
			Labels:          map[string]v1alpha1.LabelValue{"alertname": "WorkerQueueDepth", "service": "demo-worker"},
			State:           v1alpha1.StateFiring,
			FirstReceivedAt: at,
			LastReceivedAt:  at,
		},
	}
}

func mustNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func requireTimeEqual(t *testing.T, field string, want, got *metav1.Time) {
	t.Helper()
	if got == nil || !want.Equal(got) {
		t.Errorf("%s: got %v, want %v", field, got, want)
	}
}

func requireInvalid(t *testing.T, err error) {
	t.Helper()
	if err == nil || !apierrors.IsInvalid(err) {
		t.Fatalf("want 422 Invalid, got %v", err)
	}
}

func TestIncidentRoundTrip(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	want := newIncident(ns, "inc-roundtrip")
	end := metav1.NewTime(time.Date(2026, 12, 3, 10, 30, 0, 0, time.UTC))
	want.Spec.EndsAt = &end
	mustNoError(t, c.Create(ctx, want))

	var got v1alpha1.Incident
	mustNoError(t, c.Get(ctx, client.ObjectKeyFromObject(want), &got))
	if got.Spec.Source != want.Spec.Source {
		t.Errorf("got %v, want %v", got.Spec.Source, want.Spec.Source)
	}
	if got.Spec.Cluster != want.Spec.Cluster {
		t.Errorf("got %v, want %v", got.Spec.Cluster, want.Spec.Cluster)
	}
	if got.Spec.Environment != want.Spec.Environment {
		t.Errorf("got %v, want %v", got.Spec.Environment, want.Spec.Environment)
	}
	if got.Spec.AlertName != want.Spec.AlertName {
		t.Errorf("got %v, want %v", got.Spec.AlertName, want.Spec.AlertName)
	}
	if got.Spec.Service != want.Spec.Service {
		t.Errorf("got %v, want %v", got.Spec.Service, want.Spec.Service)
	}
	if got.Spec.Fingerprint != want.Spec.Fingerprint {
		t.Errorf("got %v, want %v", got.Spec.Fingerprint, want.Spec.Fingerprint)
	}
	requireTimeEqual(t, "startsAt", &want.Spec.StartsAt, &got.Spec.StartsAt)
	if !reflect.DeepEqual(want.Spec.Labels, got.Spec.Labels) {
		t.Errorf("labels: got %v, want %v", got.Spec.Labels, want.Spec.Labels)
	}
	if got.Spec.State != v1alpha1.StateFiring {
		t.Errorf("got %v, want %v", got.Spec.State, v1alpha1.StateFiring)
	}
	requireTimeEqual(t, "endsAt", want.Spec.EndsAt, got.Spec.EndsAt)
	requireTimeEqual(t, "firstReceivedAt", &want.Spec.FirstReceivedAt, &got.Spec.FirstReceivedAt)
	requireTimeEqual(t, "lastReceivedAt", &want.Spec.LastReceivedAt, &got.Spec.LastReceivedAt)
}

func TestIdentityIsImmutable(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	later := metav1.NewTime(time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC))
	cases := []struct {
		name   string
		mutate func(*v1alpha1.IncidentSpec)
		// withoutLabels creates the object with no spec.labels first.
		withoutLabels bool
	}{
		{name: "source", mutate: func(s *v1alpha1.IncidentSpec) { s.Source = "other" }},
		{name: "cluster", mutate: func(s *v1alpha1.IncidentSpec) { s.Cluster = "other" }},
		{name: "environment", mutate: func(s *v1alpha1.IncidentSpec) { s.Environment = "prod" }},
		{name: "alertName", mutate: func(s *v1alpha1.IncidentSpec) { s.AlertName = "Other" }},
		{name: "service", mutate: func(s *v1alpha1.IncidentSpec) { s.Service = "other" }},
		{name: "fingerprint", mutate: func(s *v1alpha1.IncidentSpec) { s.Fingerprint = "zzz" }},
		{name: "startsAt", mutate: func(s *v1alpha1.IncidentSpec) { s.StartsAt = later }},
		{name: "labels changed", mutate: func(s *v1alpha1.IncidentSpec) { s.Labels = map[string]v1alpha1.LabelValue{"shard": "a"} }},
		{name: "labels removed", mutate: func(s *v1alpha1.IncidentSpec) { s.Labels = nil }},
		{name: "labels added", withoutLabels: true, mutate: func(s *v1alpha1.IncidentSpec) { s.Labels = map[string]v1alpha1.LabelValue{"shard": "a"} }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc := newIncident(ns, "inc-immutable-"+string(rune('a'+i)))
			if tc.withoutLabels {
				inc.Spec.Labels = nil
			}
			mustNoError(t, c.Create(ctx, inc))

			tc.mutate(&inc.Spec)
			requireInvalid(t, c.Update(ctx, inc))
		})
	}

	t.Run("mutable fields still update", func(t *testing.T) {
		inc := newIncident(ns, "inc-mutable")
		mustNoError(t, c.Create(ctx, inc))
		inc.Spec.LastReceivedAt = later
		end := later
		inc.Spec.EndsAt = &end
		mustNoError(t, c.Update(ctx, inc))
	})
}

func TestResolvedNeverReturnsToFiring(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	inc := newIncident(ns, "inc-resolve")
	mustNoError(t, c.Create(ctx, inc))

	inc.Spec.State = v1alpha1.StateResolved
	mustNoError(t, c.Update(ctx, inc))

	inc.Spec.State = v1alpha1.StateFiring
	requireInvalid(t, c.Update(ctx, inc))
}

func TestResolvedCanStillBeUpdated(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	inc := newIncident(ns, "inc-resolved-update")
	inc.Spec.State = v1alpha1.StateResolved
	mustNoError(t, c.Create(ctx, inc))

	inc.Spec.LastReceivedAt = metav1.NewTime(inc.Spec.LastReceivedAt.Add(time.Minute))
	mustNoError(t, c.Update(ctx, inc))

	var got v1alpha1.Incident
	mustNoError(t, c.Get(ctx, client.ObjectKeyFromObject(inc), &got))
	requireTimeEqual(t, "lastReceivedAt", &inc.Spec.LastReceivedAt, &got.Spec.LastReceivedAt)
}

func TestStateMustBeKnown(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	inc := newIncident(ns, "inc-paused")
	inc.Spec.State = "paused"
	requireInvalid(t, c.Create(ctx, inc))
}

func TestRequiredFields(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	t.Run("fingerprint", func(t *testing.T) {
		inc := newIncident(ns, "inc-no-fingerprint")
		inc.Spec.Fingerprint = ""
		requireInvalid(t, c.Create(ctx, inc))
	})
	t.Run("startsAt", func(t *testing.T) {
		inc := newIncident(ns, "inc-no-startsat")
		inc.Spec.StartsAt = metav1.Time{}
		requireInvalid(t, c.Create(ctx, inc))
	})
}

func TestStatusIsASubresource(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	inc := newIncident(ns, "inc-status")
	mustNoError(t, c.Create(ctx, inc))

	inc.Status.Phase = v1alpha1.PhaseFiring
	mustNoError(t, c.Update(ctx, inc))
	var got v1alpha1.Incident
	mustNoError(t, c.Get(ctx, client.ObjectKeyFromObject(inc), &got))
	if got.Status.Phase != "" {
		t.Errorf("plain update changed status.phase to %q", got.Status.Phase)
	}

	got.Status.Phase = v1alpha1.PhaseFiring
	mustNoError(t, c.Status().Update(ctx, &got))
	var after v1alpha1.Incident
	mustNoError(t, c.Get(ctx, client.ObjectKeyFromObject(inc), &after))
	if after.Status.Phase != v1alpha1.PhaseFiring {
		t.Errorf("status.phase = %q after Status().Update, want %q", after.Status.Phase, v1alpha1.PhaseFiring)
	}
}

// Alert names and stored label values are free text, bounded in length; the
// number of stored labels is bounded too.
func TestFreeTextFieldsAreBounded(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	long := strings.Repeat("é", 128) // 256 characters at most, 256 bytes
	t.Run("free text within bounds is accepted", func(t *testing.T) {
		inc := newIncident(ns, "inc-free-text")
		inc.Spec.Labels = map[string]v1alpha1.LabelValue{"alertname": "CPU > 90% (root)", "instance": "10.0.0.1:9100", "shard": v1alpha1.LabelValue(long)}
		for i := len(inc.Spec.Labels); i < 16; i++ {
			inc.Spec.Labels[fmt.Sprintf("k%02d", i)] = "v"
		}
		inc.Spec.AlertName = strings.Repeat("a", 256)
		mustNoError(t, c.Create(ctx, inc))
	})
	t.Run("alertName longer than 256", func(t *testing.T) {
		inc := newIncident(ns, "inc-long-alertname")
		inc.Spec.AlertName = strings.Repeat("a", 257)
		requireInvalid(t, c.Create(ctx, inc))
	})
	t.Run("label value longer than 256", func(t *testing.T) {
		inc := newIncident(ns, "inc-long-label")
		inc.Spec.Labels["shard"] = v1alpha1.LabelValue(strings.Repeat("a", 257))
		requireInvalid(t, c.Create(ctx, inc))
	})
	t.Run("more than 16 labels", func(t *testing.T) {
		inc := newIncident(ns, "inc-many-labels")
		for i := len(inc.Spec.Labels); i < 17; i++ {
			inc.Spec.Labels[fmt.Sprintf("k%02d", i)] = "v"
		}
		requireInvalid(t, c.Create(ctx, inc))
	})
}
