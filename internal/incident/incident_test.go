package incident

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var base = time.Date(2026, 11, 30, 12, 30, 30, 0, time.UTC)

func identity() Identity {
	return Identity{
		Source: "grafana-staging", Cluster: "demo", Environment: "staging",
		AlertName: "HighLatency", Service: "demo-worker", Fingerprint: "abc123",
		StartsAt: base, Labels: map[string]v1alpha1.LabelValue{"alertname": "HighLatency", "shard": "a"},
	}
}

func TestNameIsStableAndValid(t *testing.T) {
	n := Name("s", "fp", base)
	if n != Name("s", "fp", base) {
		t.Error("name is not stable")
	}
	if !regexp.MustCompile(`^inc-[0-9a-f]{20}$`).MatchString(n) {
		t.Errorf("name %q has the wrong shape", n)
	}
	for desc, other := range map[string]string{
		"source":      Name("t", "fp", base),
		"fingerprint": Name("s", "gp", base),
		"startsAt":    Name("s", "fp", base.Add(time.Second)),
	} {
		if other == n {
			t.Errorf("name does not differ when %s differs", desc)
		}
	}
}

func TestNameIgnoresOffsetAndSubSeconds(t *testing.T) {
	var names []string
	for _, s := range []string{"2026-11-30T12:30:30Z", "2026-11-30T13:30:30+01:00", "2026-11-30T12:30:30.4Z"} {
		ts, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, Name("s", "fp", ts))
	}
	if names[0] != names[1] || names[0] != names[2] {
		t.Errorf("names differ: %v", names)
	}
}

func TestNameSeparatesFields(t *testing.T) {
	if Name("a", "bc", base) == Name("ab", "c", base) {
		t.Error("source and fingerprint boundary is ambiguous")
	}
}

func TestNewFiring(t *testing.T) {
	recv := base.Add(time.Minute).Add(300 * time.Millisecond)
	spec := New(identity(), Observation{State: v1alpha1.StateFiring, ReceivedAt: recv})
	if spec.State != v1alpha1.StateFiring || spec.EndsAt != nil {
		t.Errorf("state/endsAt wrong: %v %v", spec.State, spec.EndsAt)
	}
	want := metav1.NewTime(base.Add(time.Minute))
	if !spec.FirstReceivedAt.Equal(&want) || !spec.LastReceivedAt.Equal(&want) {
		t.Errorf("received times = %v %v, want %v", spec.FirstReceivedAt, spec.LastReceivedAt, want)
	}
	if spec.Source != "grafana-staging" || spec.Cluster != "demo" || spec.Environment != "staging" ||
		spec.AlertName != "HighLatency" || spec.Service != "demo-worker" || spec.Fingerprint != "abc123" {
		t.Errorf("identity not copied: %+v", spec)
	}
	if !spec.StartsAt.Time.Equal(base) {
		t.Errorf("startsAt = %v", spec.StartsAt)
	}
	if !reflect.DeepEqual(spec.Labels, identity().Labels) {
		t.Errorf("labels = %v", spec.Labels)
	}
}

func TestNewStoresTruncatedUTC(t *testing.T) {
	id := identity()
	id.StartsAt = time.Date(2026, 11, 30, 13, 30, 30, 400_000_000, time.FixedZone("x", 3600))
	spec := New(id, Observation{State: v1alpha1.StateFiring, ReceivedAt: id.StartsAt})
	if !spec.StartsAt.Time.Equal(base) || spec.StartsAt.Location() != time.UTC {
		t.Errorf("startsAt = %v (%v)", spec.StartsAt.Time, spec.StartsAt.Location())
	}
	if spec.LastReceivedAt.Nanosecond() != 0 || spec.LastReceivedAt.Location() != time.UTC {
		t.Errorf("lastReceivedAt not truncated UTC: %v", spec.LastReceivedAt.Time)
	}
}

func TestNewResolved(t *testing.T) {
	end := base.Add(5 * time.Minute)
	recv := base.Add(6 * time.Minute)
	spec := New(identity(), Observation{State: v1alpha1.StateResolved, EndsAt: end, ReceivedAt: recv})
	if spec.State != v1alpha1.StateResolved {
		t.Errorf("state = %v", spec.State)
	}
	if spec.EndsAt == nil || !spec.EndsAt.Time.Equal(end) {
		t.Errorf("endsAt = %v, want %v", spec.EndsAt, end)
	}
	if !spec.FirstReceivedAt.Time.Equal(recv) || !spec.LastReceivedAt.Time.Equal(recv) {
		t.Errorf("received times = %v %v", spec.FirstReceivedAt, spec.LastReceivedAt)
	}
}

func TestNewResolvedZeroEndsAt(t *testing.T) {
	spec := New(identity(), Observation{State: v1alpha1.StateResolved, ReceivedAt: base})
	if spec.State != v1alpha1.StateResolved || spec.EndsAt != nil {
		t.Errorf("state=%v endsAt=%v", spec.State, spec.EndsAt)
	}
}

func TestNewCopiesLabels(t *testing.T) {
	id := identity()
	spec := New(id, Observation{State: v1alpha1.StateFiring, ReceivedAt: base})
	id.Labels["shard"] = "changed"
	if spec.Labels["shard"] != "a" {
		t.Error("labels share the caller's map")
	}
}

func at(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }

func existing(state v1alpha1.IncidentState, endsAt time.Time, last time.Time) v1alpha1.IncidentSpec {
	obs := Observation{State: state, EndsAt: endsAt, ReceivedAt: at(1)}
	spec := New(identity(), obs)
	spec.LastReceivedAt = metav1.NewTime(last)
	return spec
}

func TestMerge(t *testing.T) {
	firing, resolved := v1alpha1.StateFiring, v1alpha1.StateResolved
	end1, end2 := at(10), at(20)
	tests := []struct {
		name        string
		existing    v1alpha1.IncidentSpec
		obs         Observation
		wantState   v1alpha1.IncidentState
		wantEndsAt  *time.Time
		wantLast    time.Time
		wantChanged bool
	}{
		{"firing+firing", existing(firing, time.Time{}, at(1)),
			Observation{State: firing, ReceivedAt: at(2)}, firing, nil, at(2), true},
		{"firing+resolved", existing(firing, time.Time{}, at(1)),
			Observation{State: resolved, EndsAt: end1, ReceivedAt: at(2)}, resolved, &end1, at(2), true},
		{"resolved+firing", existing(resolved, end1, at(5)),
			Observation{State: firing, ReceivedAt: at(6)}, resolved, &end1, at(6), true},
		{"resolved+resolved", existing(resolved, end1, at(5)),
			Observation{State: resolved, EndsAt: end2, ReceivedAt: at(6)}, resolved, &end1, at(6), true},
		{"resolved(no endsAt)+resolved gets first real endsAt", existing(resolved, time.Time{}, at(5)),
			Observation{State: resolved, EndsAt: end2, ReceivedAt: at(6)}, resolved, &end2, at(6), true},
		{"firing+resolved without endsAt", existing(firing, time.Time{}, at(1)),
			Observation{State: resolved, ReceivedAt: at(2)}, resolved, nil, at(2), true},
		{"identical redelivery within the same second", existing(firing, time.Time{}, at(1)),
			Observation{State: firing, ReceivedAt: at(1).Add(400 * time.Millisecond)}, firing, nil, at(1), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := *tt.existing.DeepCopy()
			got, changed := Merge(tt.existing, tt.obs)
			if got.State != tt.wantState {
				t.Errorf("state = %v, want %v", got.State, tt.wantState)
			}
			switch {
			case tt.wantEndsAt == nil && got.EndsAt != nil:
				t.Errorf("endsAt = %v, want unset", got.EndsAt)
			case tt.wantEndsAt != nil && (got.EndsAt == nil || !got.EndsAt.Time.Equal(*tt.wantEndsAt)):
				t.Errorf("endsAt = %v, want %v", got.EndsAt, *tt.wantEndsAt)
			}
			if !got.LastReceivedAt.Time.Equal(tt.wantLast) {
				t.Errorf("lastReceivedAt = %v, want %v", got.LastReceivedAt.Time, tt.wantLast)
			}
			if changed != tt.wantChanged {
				t.Errorf("changed = %v, want %v", changed, tt.wantChanged)
			}
			if !reflect.DeepEqual(tt.existing, before) {
				t.Error("Merge modified its input")
			}
		})
	}
}

func TestMergeNeverMovesTimeBackwards(t *testing.T) {
	ex := existing(v1alpha1.StateFiring, time.Time{}, at(5))
	got, changed := Merge(ex, Observation{State: v1alpha1.StateFiring, ReceivedAt: at(2)})
	if changed || !got.LastReceivedAt.Time.Equal(at(5)) {
		t.Errorf("changed=%v last=%v", changed, got.LastReceivedAt.Time)
	}

	got, changed = Merge(ex, Observation{State: v1alpha1.StateResolved, EndsAt: at(3), ReceivedAt: at(2)})
	if !changed || got.State != v1alpha1.StateResolved {
		t.Errorf("older resolved did not resolve: changed=%v state=%v", changed, got.State)
	}
	if !got.LastReceivedAt.Time.Equal(at(5)) {
		t.Errorf("lastReceivedAt moved backwards: %v", got.LastReceivedAt.Time)
	}
	if got.EndsAt == nil || !got.EndsAt.Time.Equal(at(3)) {
		t.Errorf("endsAt = %v", got.EndsAt)
	}
}

func TestMergeLeavesIdentityAlone(t *testing.T) {
	for _, st := range []v1alpha1.IncidentState{v1alpha1.StateFiring, v1alpha1.StateResolved} {
		for _, obsState := range []v1alpha1.IncidentState{v1alpha1.StateFiring, v1alpha1.StateResolved} {
			ex := existing(st, at(3), at(4))
			got, _ := Merge(ex, Observation{State: obsState, EndsAt: at(9), ReceivedAt: at(8)})
			a, b := ex, got
			a.State, b.State = "", ""
			a.EndsAt, b.EndsAt = nil, nil
			a.LastReceivedAt, b.LastReceivedAt = metav1.Time{}, metav1.Time{}
			if !reflect.DeepEqual(a, b) {
				t.Errorf("%s+%s changed identity or firstReceivedAt:\n%+v\n%+v", st, obsState, ex, got)
			}
		}
	}
}

func TestMergeResolvedZeroEndsAt(t *testing.T) {
	ex := existing(v1alpha1.StateFiring, time.Time{}, at(1))
	got, changed := Merge(ex, Observation{State: v1alpha1.StateResolved, ReceivedAt: at(2)})
	if !changed || got.State != v1alpha1.StateResolved || got.EndsAt != nil {
		t.Errorf("changed=%v state=%v endsAt=%v", changed, got.State, got.EndsAt)
	}
}

func TestSuccessorIsStableAndDistinct(t *testing.T) {
	first := Name("src", "fp", time.Date(2026, 11, 30, 12, 30, 30, 0, time.UTC))
	second, third := Successor(first), Successor(Successor(first))
	if second != Successor(first) {
		t.Error("Successor is not deterministic")
	}
	if second == first || third == second || third == first {
		t.Errorf("names collide: %s %s %s", first, second, third)
	}
	if len(second) != len(first) || !strings.HasPrefix(second, "inc-") {
		t.Errorf("successor name %q does not look like %q", second, first)
	}
}
