package v1alpha1_test

import (
	"context"
	"encoding/json"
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

// fullInvestigation is an investigation with every field set.
func fullInvestigation() *v1alpha1.Investigation {
	at := func(m int) metav1.Time { return metav1.NewTime(time.Date(2026, 12, 3, 10, m, 0, 0, time.UTC)) }
	observed := at(9)
	return &v1alpha1.Investigation{
		Outcome:         v1alpha1.OutcomePartial,
		StartedAt:       at(10),
		CompletedAt:     at(11),
		Window:          &v1alpha1.TimeWindow{Start: at(0), End: at(10)},
		Target:          &v1alpha1.InvestigationTarget{Namespace: "staging-demo", Deployment: "demo-worker"},
		Playbook:        &v1alpha1.PlaybookRef{ID: "test.worker-capacity", Version: 1, Revision: "sha256:0123456789ab"},
		CatalogRevision: "sha256:ba9876543210",
		Evidence: []v1alpha1.EvidenceRecord{
			{ID: "E1", QueryID: "queue.oldest_message_age", Source: "prometheus", State: "available", Value: "0.97", Unit: "s", ObservedAt: &observed},
			{ID: "E2", QueryID: "worker.ready_replicas", Source: "kubernetes", State: "error", Unit: "replicas", ErrorClass: "timeout"},
		},
		Decision: &v1alpha1.DecisionRecord{
			Kind: "query", QueryID: "worker.ready_replicas", Hypothesis: "Not enough evidence.",
			Missing: []string{"E2"}, FailedCondition: "worker.ready_replicas",
		},
		Timeline: []v1alpha1.TimelineEvent{
			{Time: at(5), Type: "Normal", Object: "Deployment/demo-worker", Reason: "ScalingReplicaSet", Message: "Scaled up"},
		},
		TimelineState: v1alpha1.TimelineTruncated,
	}
}

func TestInvestigationRoundTrip(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	inc := newIncident(ns, "inc-investigation")
	mustNoError(t, c.Create(ctx, inc))
	want := fullInvestigation()
	inc.Status.Investigation = want
	mustNoError(t, c.Status().Update(ctx, inc))

	var got v1alpha1.Incident
	mustNoError(t, c.Get(ctx, client.ObjectKeyFromObject(inc), &got))
	// Compare the encoded form: decoded times are in the local zone.
	gotJSON, err := json.Marshal(got.Status.Investigation)
	mustNoError(t, err)
	wantJSON, err := json.Marshal(want)
	mustNoError(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("investigation:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestInvestigationIsBounded(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	cases := []struct {
		name   string
		mutate func(*v1alpha1.Investigation)
	}{
		{"33 evidence records", func(inv *v1alpha1.Investigation) {
			inv.Evidence = nil
			for i := 1; i <= 33; i++ {
				inv.Evidence = append(inv.Evidence, v1alpha1.EvidenceRecord{
					ID: fmt.Sprintf("E%d", i), QueryID: "q", Source: "prometheus", State: "missing", Unit: "s",
				})
			}
		}},
		{"11 timeline events", func(inv *v1alpha1.Investigation) {
			for len(inv.Timeline) < 11 {
				inv.Timeline = append(inv.Timeline, inv.Timeline[0])
			}
		}},
		{"257-character message", func(inv *v1alpha1.Investigation) {
			inv.Timeline[0].Message = strings.Repeat("é", 257)
		}},
		{"513-character hypothesis", func(inv *v1alpha1.Investigation) {
			inv.Decision.Hypothesis = strings.Repeat("é", 513)
		}},
		{"unknown outcome", func(inv *v1alpha1.Investigation) { inv.Outcome = "Done" }},
		{"unknown state", func(inv *v1alpha1.Investigation) { inv.Evidence[0].State = "stale" }},
		{"unknown kind", func(inv *v1alpha1.Investigation) { inv.Decision.Kind = "scale" }},
		{"unknown timeline state", func(inv *v1alpha1.Investigation) { inv.TimelineState = "Lost" }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc := newIncident(ns, "inc-bounded-"+string(rune('a'+i)))
			mustNoError(t, c.Create(ctx, inc))
			inc.Status.Investigation = fullInvestigation()
			tc.mutate(inc.Status.Investigation)
			requireInvalid(t, c.Status().Update(ctx, inc))
		})
	}

	t.Run("at the limits is accepted", func(t *testing.T) {
		inc := newIncident(ns, "inc-bounded-limits")
		mustNoError(t, c.Create(ctx, inc))
		inv := fullInvestigation()
		inv.Evidence = nil
		for i := 1; i <= 32; i++ {
			inv.Evidence = append(inv.Evidence, v1alpha1.EvidenceRecord{
				ID: fmt.Sprintf("E%d", i), QueryID: "q", Source: "prometheus", State: "missing", Unit: "s",
			})
		}
		for len(inv.Timeline) < 10 {
			inv.Timeline = append(inv.Timeline, inv.Timeline[0])
		}
		inv.Timeline[0].Message = strings.Repeat("é", 256)
		inv.Decision.Hypothesis = strings.Repeat("é", 512)
		inc.Status.Investigation = inv
		mustNoError(t, c.Status().Update(ctx, inc))
	})
}

// fullAdvice is an assessment at its limits: five reads, three hypotheses,
// a 300-character text.
func fullAdvice() *v1alpha1.Advice {
	at := func(m int) metav1.Time { return metav1.NewTime(time.Date(2026, 12, 3, 10, m, 0, 0, time.UTC)) }
	observed := at(9)
	adv := &v1alpha1.Advice{
		State: v1alpha1.AdviceComplete, Model: "some-model", PromptRevision: "sha256:0123456789ab",
		StartedAt: at(11), CompletedAt: at(12), Dropped: 1,
	}
	for i := 9; i < 9+v1alpha1.MaxAdviceReads; i++ {
		adv.Reads = append(adv.Reads, v1alpha1.EvidenceRecord{
			ID: fmt.Sprintf("E%d", i), QueryID: "q", Source: "prometheus", State: "available", Value: "1", Unit: "s",
			ObservedAt: &observed, RequestedBy: v1alpha1.RequestedByModel,
		})
	}
	adv.Reads[0].RequestedBy = v1alpha1.RequestedByPlaybook
	for range v1alpha1.MaxAdviceHypotheses {
		adv.Hypotheses = append(adv.Hypotheses, v1alpha1.AdviceHypothesis{
			Text: strings.Repeat("é", v1alpha1.MaxAdviceText), Evidence: []string{"E1", "E9"},
		})
	}
	return adv
}

func TestAdviceRoundTrip(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	inc := newIncident(ns, "inc-advice")
	mustNoError(t, c.Create(ctx, inc))
	want := fullInvestigation()
	want.Advice = fullAdvice()
	inc.Status.Investigation = want
	mustNoError(t, c.Status().Update(ctx, inc))

	var got v1alpha1.Incident
	mustNoError(t, c.Get(ctx, client.ObjectKeyFromObject(inc), &got))
	gotJSON, err := json.Marshal(got.Status.Investigation)
	mustNoError(t, err)
	wantJSON, err := json.Marshal(want)
	mustNoError(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("investigation:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestAdviceIsBounded(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	cases := []struct {
		name   string
		mutate func(*v1alpha1.Advice)
	}{
		{"unknown state", func(a *v1alpha1.Advice) { a.State = "Maybe" }},
		{"4 hypotheses", func(a *v1alpha1.Advice) { a.Hypotheses = append(a.Hypotheses, a.Hypotheses[0]) }},
		{"301-character text", func(a *v1alpha1.Advice) { a.Hypotheses[0].Text = strings.Repeat("é", v1alpha1.MaxAdviceText+1) }},
		{"hypothesis without evidence", func(a *v1alpha1.Advice) { a.Hypotheses[0].Evidence = []string{} }},
		{"17 cited records", func(a *v1alpha1.Advice) {
			a.Hypotheses[0].Evidence = nil
			for i := range v1alpha1.MaxAdviceCitations + 1 {
				a.Hypotheses[0].Evidence = append(a.Hypotheses[0].Evidence, fmt.Sprintf("E%d", i+1))
			}
		}},
		{"14 reads", func(a *v1alpha1.Advice) {
			// The CRD allows what an agent's assessment may hold.
			for i := len(a.Reads); i <= v1alpha1.MaxAgentReads; i++ {
				r := a.Reads[4]
				r.ID = fmt.Sprintf("E%d", 100+i)
				a.Reads = append(a.Reads, r)
			}
		}},
		{"unknown requester", func(a *v1alpha1.Advice) { a.Reads[0].RequestedBy = "operator" }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc := newIncident(ns, "inc-advice-bounded-"+string(rune('a'+i)))
			mustNoError(t, c.Create(ctx, inc))
			inc.Status.Investigation = fullInvestigation()
			inc.Status.Investigation.Advice = fullAdvice()
			tc.mutate(inc.Status.Investigation.Advice)
			requireInvalid(t, c.Status().Update(ctx, inc))
		})
	}
}

func fullDelivery() *v1alpha1.Delivery {
	at := metav1.NewTime(time.Date(2026, 12, 3, 10, 5, 0, 0, time.UTC))
	return &v1alpha1.Delivery{
		Channel: "C0123456789", TS: "1764756300.000100", Hash: "sha256:" + strings.Repeat("a", 64),
		DeliveredAt: &at, Closed: true, State: v1alpha1.DeliveryFailed, ErrorClass: "rate_limited", Attempts: 3,
	}
}

func TestDeliveryRoundTrip(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	inc := newIncident(ns, "inc-delivery")
	mustNoError(t, c.Create(ctx, inc))
	want := fullDelivery()
	inc.Status.Delivery = want
	mustNoError(t, c.Status().Update(ctx, inc))

	var got v1alpha1.Incident
	mustNoError(t, c.Get(ctx, client.ObjectKeyFromObject(inc), &got))
	gotJSON, err := json.Marshal(got.Status.Delivery)
	mustNoError(t, err)
	wantJSON, err := json.Marshal(want)
	mustNoError(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("delivery:\n got %s\nwant %s", gotJSON, wantJSON)
	}
	for _, field := range []string{"channel", "ts", "hash", "deliveredAt", "closed", "state", "errorClass", "attempts"} {
		if !strings.Contains(string(gotJSON), `"`+field+`"`) {
			t.Errorf("delivery JSON lacks %q: %s", field, gotJSON)
		}
	}
}

func TestDeliveryIsBounded(t *testing.T) {
	_, _, c := testenv.Start(t)
	ctx := context.Background()
	ns := testenv.Namespace(t, c)

	cases := []struct {
		name   string
		mutate func(*v1alpha1.Delivery)
	}{
		{"unknown state", func(d *v1alpha1.Delivery) { d.State = "Sent" }},
		{"unknown error class", func(d *v1alpha1.Delivery) { d.ErrorClass = "other" }},
		{"33-character ts", func(d *v1alpha1.Delivery) { d.TS = strings.Repeat("1", 33) }},
		{"33-character channel", func(d *v1alpha1.Delivery) { d.Channel = "C" + strings.Repeat("1", 32) }},
		{"81-character hash", func(d *v1alpha1.Delivery) { d.Hash = strings.Repeat("a", 81) }},
		{"negative attempts", func(d *v1alpha1.Delivery) { d.Attempts = -1 }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inc := newIncident(ns, "inc-delivery-bounded-"+string(rune('a'+i)))
			mustNoError(t, c.Create(ctx, inc))
			inc.Status.Delivery = fullDelivery()
			tc.mutate(inc.Status.Delivery)
			requireInvalid(t, c.Status().Update(ctx, inc))
		})
	}

	t.Run("every error class and the empty one are accepted", func(t *testing.T) {
		for i, class := range []string{"", "unreachable", "timeout", "rate_limited", "auth", "channel", "rejected"} {
			inc := newIncident(ns, "inc-delivery-class-"+string(rune('a'+i)))
			mustNoError(t, c.Create(ctx, inc))
			inc.Status.Delivery = fullDelivery()
			inc.Status.Delivery.ErrorClass = class
			mustNoError(t, c.Status().Update(ctx, inc))
		}
	})
}
