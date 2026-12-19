package triage_test

import (
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/triage"
)

var (
	t0  = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	win = evidence.Window{Start: t0.Add(-15 * time.Minute), End: t0}
)

type (
	row     = evidence.Row
	finding = triage.Finding
)

// rec is the record T<n> in the given state, as the investigation stores it.
func rec(n int, state evidence.State) evidence.Evidence {
	q := triage.Queries()[n-1]
	e := evidence.Evidence{
		ID: triage.ID(n - 1), Source: q.Source, QueryID: q.ID, Unit: q.Unit,
		Start: win.Start, End: win.End, State: state,
	}
	switch state {
	case evidence.StateAvailable:
		e.ObservedAt = t0
	case evidence.StateError:
		e.ErrorClass = evidence.ClassForbidden
	}
	return e
}

// val is T<n>, available, with one value.
func val(n int, v float64) evidence.Evidence {
	e := rec(n, evidence.StateAvailable)
	e.Value = v
	return e
}

// tab is T<n>, available, with rows.
func tab(n int, rows ...row) evidence.Evidence {
	e := rec(n, evidence.StateAvailable)
	e.Rows = rows
	return e
}

// as returns e in another state with its value and rows kept: what a rule
// would fire on if it looked at the numbers and not at the state.
func as(e evidence.Evidence, state evidence.State) evidence.Evidence {
	n := slices.IndexFunc(triage.Queries(), func(q evidence.Query) bool { return q.ID == e.QueryID }) + 1
	out := rec(n, state)
	out.Value, out.Rows = e.Value, e.Rows
	return out
}

// healthy is a workload with nothing to report: every scalar a rule reads is
// available and no rule fires. No pod waits or was terminated, so those
// tables are missing, as a table without rows is.
func healthy() []evidence.Evidence {
	return []evidence.Evidence{
		val(1, 3), val(2, 3), val(3, 0),
		rec(4, evidence.StateMissing), rec(5, evidence.StateMissing),
		val(6, 0), val(7, 86400), val(8, 0), val(9, 3), val(10, 10),
		tab(11, row{Label: "Pulled", Value: 3}, row{Label: "Started", Value: 3}),
		val(12, 0), val(13, 0),
	}
}

// with returns the healthy records with those in changed put in place of the
// records of the same query.
func with(changed ...evidence.Evidence) []evidence.Evidence {
	out := healthy()
	for _, c := range changed {
		i := slices.IndexFunc(out, func(e evidence.Evidence) bool { return e.QueryID == c.QueryID })
		out[i] = c
	}
	return out
}

// without returns the healthy records less T<n>…: reads that were never made.
func without(ns ...int) []evidence.Evidence {
	var out []evidence.Evidence
	for i, e := range healthy() {
		if !slices.Contains(ns, i+1) {
			out = append(out, e)
		}
	}
	return out
}

func f(kind v1alpha1.FindingKind, ids ...string) finding {
	return finding{Kind: kind, Evidence: ids}
}

func TestFindings(t *testing.T) {
	const (
		missing = evidence.StateMissing
		failed  = evidence.StateError
	)
	crash := tab(4, row{Label: "CrashLoopBackOff", Value: 2})
	oom := tab(5, row{Label: "Error", Value: 3}, row{Label: "OOMKilled", Value: 1})
	for _, tc := range []struct {
		name    string
		records []evidence.Evidence
		want    []finding
	}{
		{"a healthy workload", healthy(), nil},
		{"no records", nil, nil},

		// CrashLoop
		{"crash loop", with(crash, val(3, 7)), []finding{f("CrashLoop", "T4", "T3")}},
		{"crash loop among other reasons",
			with(tab(4, row{Label: "ContainerCreating", Value: 5}, row{Label: "CrashLoopBackOff", Value: 1})),
			[]finding{f("CrashLoop", "T4", "T3")}},
		{"crash loop, restarts missing", with(crash, as(val(3, 7), missing)), []finding{f("CrashLoop", "T4")}},
		{"crash loop, restarts unreadable", with(crash, as(val(3, 7), failed)), []finding{f("CrashLoop", "T4")}},
		{"crash loop, restarts not read", slices.Concat(without(3, 4), []evidence.Evidence{crash}), []finding{f("CrashLoop", "T4")}},
		{"waiting for something else", with(tab(4, row{Label: "ContainerCreating", Value: 2}, row{Label: "PodInitializing", Value: 1})), nil},
		{"a reason that only resembles a crash loop",
			with(tab(4, row{Label: "crashloopbackoff", Value: 1}, row{Label: "CrashLoopBackOff_", Value: 1}, row{Label: "NotCrashLoopBackOff", Value: 1})), nil},
		{"a crash loop row that counts no pod", with(tab(4, row{Label: "CrashLoopBackOff", Value: 0}), val(3, 7)), nil},
		{"waiting table missing", with(as(crash, missing), val(3, 7)), nil},
		{"waiting table unreadable", with(as(crash, failed), val(3, 7)), nil},
		{"restarts alone", with(val(3, 7)), nil},
		{"crash loop reason among the terminations", with(tab(5, row{Label: "CrashLoopBackOff", Value: 2})), nil},
		{"a value where the waiting table should be", with(val(4, 2)), nil},

		// ImagePull
		{"ErrImagePull", with(tab(4, row{Label: "ErrImagePull", Value: 1})), []finding{f("ImagePull", "T4")}},
		{"ImagePullBackOff", with(tab(4, row{Label: "ImagePullBackOff", Value: 3})), []finding{f("ImagePull", "T4")}},
		{"InvalidImageName", with(tab(4, row{Label: "InvalidImageName", Value: 1})), []finding{f("ImagePull", "T4")}},
		{"ErrImageNeverPull", with(tab(4, row{Label: "ErrImageNeverPull", Value: 1})), []finding{f("ImagePull", "T4")}},
		{"two image pull reasons are one finding",
			with(tab(4, row{Label: "ImagePullBackOff", Value: 2}, row{Label: "ErrImagePull", Value: 1})),
			[]finding{f("ImagePull", "T4")}},
		{"image pull never cites the restarts", with(tab(4, row{Label: "ErrImagePull", Value: 1}), val(3, 4)), []finding{f("ImagePull", "T4")}},
		{"an image pull row that counts no pod", with(tab(4, row{Label: "ErrImagePull", Value: 0})), nil},
		{"image pull, table missing", with(as(tab(4, row{Label: "ErrImagePull", Value: 1}), missing)), nil},
		{"image pull, table unreadable", with(as(tab(4, row{Label: "ImagePullBackOff", Value: 1}), failed)), nil},
		{"crash loop and image pull",
			with(tab(4, row{Label: "ImagePullBackOff", Value: 2}, row{Label: "CrashLoopBackOff", Value: 1})),
			[]finding{f("CrashLoop", "T4", "T3"), f("ImagePull", "T4")}},

		// OOMKilled
		{"out of memory", with(oom), []finding{f("OOMKilled", "T5")}},
		{"terminated for another reason", with(tab(5, row{Label: "Error", Value: 3}, row{Label: "Completed", Value: 1})), nil},
		{"an out-of-memory row that counts no pod", with(tab(5, row{Label: "OOMKilled", Value: 0})), nil},
		{"out of memory, table missing", with(as(oom, missing)), nil},
		{"out of memory, table unreadable", with(as(oom, failed)), nil},
		{"out-of-memory reason among the waiting", with(tab(4, row{Label: "OOMKilled", Value: 1})), nil},
		{"out-of-memory reason among the events", with(tab(11, row{Label: "OOMKilled", Value: 4}, row{Label: "CrashLoopBackOff", Value: 4})), nil},

		// Unschedulable
		{"unschedulable", with(val(6, 1)), []finding{f("Unschedulable", "T6")}},
		{"unschedulable, missing", with(as(val(6, 4), missing)), nil},
		{"unschedulable, unreadable", with(as(val(6, 4), failed)), nil},
		{"rows where the unschedulable count should be", with(tab(6, row{Label: "Unschedulable", Value: 4})), nil},

		// ReplicasNotReady
		{"replicas not ready", with(val(2, 1)), []finding{f("ReplicasNotReady", "T1", "T2")}},
		{"no replica ready", with(val(2, 0)), []finding{f("ReplicasNotReady", "T1", "T2")}},
		{"more ready than desired", with(val(1, 2), val(2, 3)), nil},
		{"scaled to nothing", with(val(1, 0), val(2, 0)), nil},
		{"ready replicas missing", with(as(val(2, 0), missing)), nil},
		{"ready replicas unreadable", with(as(val(2, 0), failed)), nil},
		{"desired replicas missing", with(as(val(1, 3), missing), val(2, 1)), nil},
		{"desired replicas unreadable", with(as(val(1, 3), failed), val(2, 1)), nil},
		{"desired replicas not read", slices.Concat(without(1, 2), []evidence.Evidence{val(2, 1)}), nil},
		{"ready replicas not read", without(2), nil},

		// RolloutInWindow
		{"rollout in the window", with(val(8, 1), val(7, 540)), []finding{f("RolloutInWindow", "T8", "T7")}},
		{"rollout in the window, age missing", with(val(8, 2), as(val(7, 540), missing)), []finding{f("RolloutInWindow", "T8")}},
		{"rollout in the window, age unreadable", with(val(8, 2), as(val(7, 540), failed)), []finding{f("RolloutInWindow", "T8")}},
		{"a young rollout outside the window", with(val(7, 1)), nil},
		{"rollout revisions missing", with(as(val(8, 2), missing)), nil},
		{"rollout revisions unreadable", with(as(val(8, 2), failed)), nil},

		// AutoscalerAtMax
		{"autoscaler at its maximum", with(val(9, 10)), []finding{f("AutoscalerAtMax", "T9", "T10")}},
		{"autoscaler wants more than its maximum", with(val(9, 12)), []finding{f("AutoscalerAtMax", "T9", "T10")}},
		{"autoscaler below its maximum", with(val(9, 9)), nil},
		{"no autoscaler", with(rec(9, missing), rec(10, missing)), nil},
		{"autoscaler unreadable", with(as(val(9, 10), failed), as(val(10, 10), failed)), nil},
		{"autoscaler maximum missing", with(val(9, 10), as(val(10, 10), missing)), nil},
		{"autoscaler maximum unreadable", with(val(9, 10), as(val(10, 0), failed)), nil},
		{"autoscaler's wish missing", with(as(val(9, 10), missing)), nil},
		{"autoscaler not read", without(9, 10), nil},
		{"autoscaler maximum not read", slices.Concat(without(9, 10), []evidence.Evidence{val(9, 10)}), nil},

		// Recurring
		{"recurring", with(val(12, 2)), []finding{f("Recurring", "T12")}},
		{"earlier episodes missing", with(as(val(12, 2), missing)), nil},
		{"earlier episodes unreadable", with(as(val(12, 2), failed)), nil},

		// ConcurrentIncidents
		{"concurrent incidents", with(val(13, 1)), []finding{f("ConcurrentIncidents", "T13")}},
		{"firing elsewhere missing", with(as(val(13, 1), missing)), nil},
		{"firing elsewhere unreadable", with(as(val(13, 1), failed)), nil},

		// Records that are not what the investigation stores.
		{"a value that is not a number", with(val(6, math.NaN()), val(12, math.NaN()), val(1, math.NaN()), val(9, math.NaN())), nil},
		{"a value that is not finite", with(val(6, math.Inf(1)), val(1, math.Inf(1)), val(10, math.Inf(-1))), nil},
		{"a record of another query", append(healthy(), evidence.Evidence{
			ID: "E1", Source: evidence.SourceKubernetes, QueryID: "worker.pods_unschedulable", State: evidence.StateAvailable, Value: 4,
		}), nil},
		{"a record without an ID cannot be cited", with(unnamed(val(6, 2)), unnamed(val(12, 2))), nil},
		{"an optional record without an ID is left out", with(crash, unnamed(val(3, 7))), []finding{f("CrashLoop", "T4")}},
		{"an optional record that holds no value is left out",
			with(crash, tab(3, row{Label: "demo-worker-abc", Value: 7}), val(8, 1), val(7, math.Inf(1))),
			[]finding{f("CrashLoop", "T4"), f("RolloutInWindow", "T8")}},
		{"a query answered twice is answered by neither", append(with(val(6, 2)), val(6, 0)), nil},
		{"a query answered twice, the other way round", append(healthy(), val(6, 2)), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := triage.Findings(tc.records)
			if len(got) != 0 || len(tc.want) != 0 {
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("got  %v\nwant %v", got, tc.want)
				}
			}
			checkFindings(t, tc.records, got)
		})
	}
}

// unnamed is e before the investigation numbered it.
func unnamed(e evidence.Evidence) evidence.Evidence {
	e.ID = ""
	return e
}

// everything is a workload in every kind of trouble at once.
func everything() []evidence.Evidence {
	return []evidence.Evidence{
		val(1, 6), val(2, 1), val(3, 41),
		tab(4, row{Label: "CrashLoopBackOff", Value: 3}, row{Label: "ImagePullBackOff", Value: 1}),
		tab(5, row{Label: "OOMKilled", Value: 2}, row{Label: "Error", Value: 1}),
		val(6, 1), val(7, 300), val(8, 1), val(9, 6), val(10, 6),
		tab(11, row{Label: "BackOff", Value: 40}, row{Label: "FailedScheduling", Value: 2}),
		val(12, 3), val(13, 2),
	}
}

// TestFindingsOrder: every rule at once gives the findings in the order of
// the v1alpha1.Finding* constants, whatever order the records come in.
func TestFindingsOrder(t *testing.T) {
	want := []finding{
		f(v1alpha1.FindingCrashLoop, "T4", "T3"),
		f(v1alpha1.FindingImagePull, "T4"),
		f(v1alpha1.FindingOOMKilled, "T5"),
		f(v1alpha1.FindingUnschedulable, "T6"),
		f(v1alpha1.FindingReplicasNotReady, "T1", "T2"),
		f(v1alpha1.FindingRolloutInWindow, "T8", "T7"),
		f(v1alpha1.FindingAutoscalerAtMax, "T9", "T10"),
		f(v1alpha1.FindingRecurring, "T12"),
		f(v1alpha1.FindingConcurrentIncidents, "T13"),
	}
	if len(want) != len(kinds) {
		t.Fatalf("the test expects %d findings for %d kinds", len(want), len(kinds))
	}
	records := everything()
	if got := triage.Findings(records); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	checkFindings(t, records, want)

	reversed := slices.Clone(records)
	slices.Reverse(reversed)
	if got := triage.Findings(reversed); !reflect.DeepEqual(got, want) {
		t.Fatalf("records in reverse order:\ngot  %v\nwant %v", got, want)
	}
}

// TestFindingsLeavesItsInputAlone: the records are the investigation's own;
// the findings share no memory with one another.
func TestFindingsLeavesItsInputAlone(t *testing.T) {
	records, same := everything(), everything()
	got := triage.Findings(records)
	if !reflect.DeepEqual(records, same) {
		t.Fatal("Findings changed its records")
	}
	got[0].Evidence[0] = "changed"
	if got[1].Evidence[0] != "T4" {
		t.Fatalf("two findings share their citations: %v", got[:2])
	}
	if again := triage.Findings(records); again[0].Evidence[0] != "T4" || again[1].Evidence[0] != "T4" {
		t.Fatalf("a caller's change reached a later call: %v", again[:2])
	}
}

// checkFindings holds for any input: what the CRD and the brief rely on.
func checkFindings(t *testing.T, records []evidence.Evidence, got []finding) {
	t.Helper()
	if len(got) > v1alpha1.MaxFindings {
		t.Errorf("%d findings, at most %d are stored", len(got), v1alpha1.MaxFindings)
	}
	available := map[string]bool{}
	for _, r := range records {
		if r.State == evidence.StateAvailable && r.ID != "" {
			available[r.ID] = true
		}
	}
	last := -1
	for _, fd := range got {
		at := slices.Index(kinds, fd.Kind)
		switch {
		case at < 0:
			t.Errorf("finding %q is not one of the v1alpha1.Finding* constants", fd.Kind)
		case at <= last:
			t.Errorf("finding %s is out of order or repeated in %v", fd.Kind, got)
		}
		last = at
		if triage.Sentence(fd.Kind) == "" {
			t.Errorf("finding %s has no sentence", fd.Kind)
		}
		if n := len(fd.Evidence); n < 1 || n > v1alpha1.MaxFindingRefs {
			t.Errorf("finding %s cites %d records, want 1 to %d", fd.Kind, n, v1alpha1.MaxFindingRefs)
		}
		cited := map[string]bool{}
		for _, id := range fd.Evidence {
			if !available[id] {
				t.Errorf("finding %s cites %q, which is not an available record", fd.Kind, id)
			}
			if cited[id] {
				t.Errorf("finding %s cites %s twice", fd.Kind, id)
			}
			cited[id] = true
		}
	}
}

// TestFindingsIgnoreWhatIsNotAvailable: over many mixed record sets, a
// record that is missing or in error changes nothing, whatever value or rows
// it carries: the findings are those of the available records alone.
func TestFindingsIgnoreWhatIsNotAvailable(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 1217))
	states := []evidence.State{evidence.StateAvailable, evidence.StateAvailable, evidence.StateMissing, evidence.StateError}
	labels := []string{"CrashLoopBackOff", "ErrImagePull", "ImagePullBackOff", "InvalidImageName",
		"ErrImageNeverPull", "OOMKilled", "ContainerCreating", "Error"}
	fired := map[v1alpha1.FindingKind]int{}
	for range 5000 {
		var records, available []evidence.Evidence
		for i, q := range triage.Queries() {
			e := rec(i+1, states[rng.IntN(len(states))])
			if q.IsTable() {
				for range 1 + rng.IntN(3) {
					e.Rows = append(e.Rows, row{Label: labels[rng.IntN(len(labels))], Value: float64(rng.IntN(3))})
				}
			} else {
				e.Value = float64(rng.IntN(4))
			}
			records = append(records, e)
			if e.State == evidence.StateAvailable {
				available = append(available, e)
			}
		}
		got, want := triage.Findings(records), triage.Findings(available)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("records %+v\ngot  %v\nwith only the available ones %v", records, got, want)
		}
		checkFindings(t, records, got)
		for _, fd := range got {
			fired[fd.Kind]++
		}
		if logs, onlyAvailable := triage.WantsLogs(records), triage.WantsLogs(available); logs != onlyAvailable {
			t.Fatalf("records %+v\nWantsLogs %v, with only the available ones %v", records, logs, onlyAvailable)
		}
	}
	for _, k := range kinds {
		if fired[k] == 0 {
			t.Errorf("%s never fired: the sweep does not exercise its rule", k)
		}
	}
}

func TestWantsLogs(t *testing.T) {
	const (
		missing = evidence.StateMissing
		failed  = evidence.StateError
	)
	for _, tc := range []struct {
		name    string
		records []evidence.Evidence
		want    bool
	}{
		{"a healthy workload", healthy(), false},
		{"no records", nil, false},
		{"restarts", with(val(3, 1)), true},
		{"fewer ready than desired", with(val(2, 2)), true},
		{"none ready", with(val(2, 0)), true},
		{"both", with(val(3, 12), val(2, 0)), true},
		{"more ready than desired", with(val(1, 2), val(2, 3)), false},
		{"restarts missing", with(as(val(3, 5), missing)), false},
		{"restarts unreadable", with(as(val(3, 5), failed)), false},
		{"ready replicas missing", with(as(val(2, 0), missing)), false},
		{"ready replicas unreadable", with(as(val(2, 0), failed)), false},
		{"desired replicas missing", with(as(val(1, 3), missing), val(2, 1)), false},
		{"desired replicas unreadable", with(as(val(1, 3), failed), val(2, 1)), false},
		{"restarts unreadable, replicas not ready", with(as(val(3, 5), failed), val(2, 1)), true},
		{"replicas unreadable, restarts", with(as(val(1, 3), failed), as(val(2, 0), failed), val(3, 2)), true},
		{"only the deployment was read", []evidence.Evidence{val(1, 3), val(2, 1)}, true},
		{"only the restarts were read", []evidence.Evidence{val(3, 2)}, true},
		{"only the ready replicas were read", []evidence.Evidence{val(2, 0)}, false},
		{"trouble that is not about containers running",
			with(val(6, 2), val(8, 1), val(9, 10), val(12, 4), val(13, 4)), false},
		{"rows where the restarts should be", with(tab(3, row{Label: "demo-worker-abc", Value: 4})), false},
		{"restarts that are not a number", with(val(3, math.NaN())), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := triage.WantsLogs(tc.records); got != tc.want {
				t.Fatalf("WantsLogs = %v, want %v", got, tc.want)
			}
		})
	}
}
