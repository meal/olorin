package slack

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/testenv"
)

// recent is the advised scenario B, its times moved so that its
// investigation completed a minute ago: the manager runs on the real clock.
func (r *rig) recent(name string) *v1alpha1.Incident {
	r.t.Helper()
	inc := r.advised(name)
	shiftTimes(inc, time.Now().Add(-time.Minute).Sub(inc.Status.Investigation.CompletedAt.Time))
	if b, err := investigate.Brief(inc, r.know); err != nil || brief.Validate(b) != nil {
		r.t.Fatalf("test setup: the shifted incident's brief does not build: %v", err)
	}
	return inc
}

// shiftTimes moves every time of the incident's alert and stored
// investigation by d.
func shiftTimes(inc *v1alpha1.Incident, d time.Duration) {
	move := func(t *metav1.Time) {
		if t != nil && !t.IsZero() {
			t.Time = t.Add(d)
		}
	}
	move(&inc.Spec.StartsAt)
	inv := inc.Status.Investigation
	move(&inv.StartedAt)
	move(&inv.CompletedAt)
	if inv.Window != nil {
		move(&inv.Window.Start)
		move(&inv.Window.End)
	}
	for i := range inv.Evidence {
		move(inv.Evidence[i].ObservedAt)
	}
	for i := range inv.Timeline {
		move(&inv.Timeline[i].Time)
	}
	if a := inv.Advice; a != nil {
		move(&a.StartedAt)
		move(&a.CompletedAt)
		for i := range a.Reads {
			move(a.Reads[i].ObservedAt)
		}
	}
}

func startManager(t *testing.T, r *rig, opts Options) {
	t.Helper()
	_, restCfg, _ := testenv.Start(t)
	mgr, err := NewManager(restCfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
}

// eventually polls check until it returns "" or the deadline passes.
func eventually(t *testing.T, what string, check func() string) {
	t.Helper()
	end := time.Now().Add(20 * time.Second)
	var last string
	for time.Now().Before(end) {
		if last = check(); last == "" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: %s", what, last)
}

func TestNewManagerRefuses(t *testing.T) {
	know := knowledge(t)
	withSlack := &config.Config{Slack: &config.Slack{Channel: testChannel, TokenFile: "/etc/olorin/slack/token", APIURL: config.DefaultSlackAPIURL}}
	tests := []struct {
		name string
		opts Options
		want error
	}{
		{"no slack block", Options{Namespace: "olorin", Config: &config.Config{}, Knowledge: know}, ErrNoSlackConfig},
		{"no configuration", Options{Namespace: "olorin", Knowledge: know}, ErrNoSlackConfig},
		{"no knowledge", Options{Namespace: "olorin", Config: withSlack}, ErrNoKnowledge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, tt.opts); !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}
	if _, err := NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, Options{Config: withSlack, Knowledge: know}); err == nil || err.Error() != "namespace is required" {
		t.Errorf("no namespace: err = %v, want namespace is required", err)
	}
}

// TestManagerDelivers runs the delivery controller under a real manager,
// leader-elected, against the fake: a firing, investigated Incident in the
// manager's namespace is posted once; one in another namespace is not seen.
func TestManagerDelivers(t *testing.T) {
	r := newRig(t)
	other := testenv.Namespace(t, r.c)

	// Created first, so that a manager watching every namespace would most
	// likely post it before the one it serves.
	outside := r.recent("inc-outside")
	outside.Namespace = other
	received := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	outside.Spec.FirstReceivedAt, outside.Spec.LastReceivedAt = received, received
	status := outside.Status
	if err := r.c.Create(context.Background(), outside); err != nil {
		t.Fatal(err)
	}
	outside.Status = status
	if err := r.c.Status().Update(context.Background(), outside); err != nil {
		t.Fatal(err)
	}

	startManager(t, r, Options{
		Namespace: r.ns, Config: r.cfg, Knowledge: r.know,
		MetricsAddr: "0", LeaderElect: true,
		Registerer: prometheus.NewRegistry(), SkipNameValidation: true,
	})
	r.create(r.recent("inc-1"))

	eventually(t, "delivery of inc-1", func() string {
		if d := r.get("inc-1").Status.Delivery; d == nil || d.State != v1alpha1.DeliveryDelivered {
			return "not delivered yet"
		}
		return ""
	})
	// The stored hash is that of the rendered brief, not the unbuilt message.
	r.wantDelivered("inc-1")
	if msgs := r.fake.Messages(); len(msgs) != 1 {
		t.Fatalf("the fake holds %d messages, want 1", len(msgs))
	}

	var stored v1alpha1.Incident
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: other, Name: "inc-outside"}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Delivery != nil {
		t.Errorf("an incident outside the namespace was delivered: %+v", stored.Status.Delivery)
	}

	var lease coordinationv1.Lease
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: r.ns, Name: "olorin-slack"}, &lease); err != nil {
		t.Errorf("leader-election Lease olorin-slack in %s: %v", r.ns, err)
	}
}
