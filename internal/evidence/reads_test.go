package evidence

import (
	"slices"
	"strings"
	"testing"
)

// TestKubernetesReads: the three predicates split the reads the way the
// catalogue rules and the chart's permissions rely on.
func TestKubernetesReads(t *testing.T) {
	reads := KubernetesReads()
	if len(reads) != 22 || !slices.IsSorted(reads) || len(slices.Compact(slices.Clone(reads))) != len(reads) {
		t.Fatalf("KubernetesReads() = %q, want 22 different reads in order", reads)
	}
	var tables []string
	for _, r := range reads {
		if !IsKubernetesRead(r) {
			t.Errorf("IsKubernetesRead(%q) = false", r)
		}
		if IsTableRead(r) {
			tables = append(tables, r)
		}
		// Only the Deployment itself and the event list are readable without
		// triage: the chart always grants those two.
		family, _, _ := strings.Cut(r, ".")
		if want := family != "deployment" && r != ReadEventsByReason; IsWorkloadRead(r) != want {
			t.Errorf("IsWorkloadRead(%q) = %v, want %v", r, !want, want)
		}
	}
	want := []string{ReadEventsByReason, ReadPodsRestartsByPod, ReadPodsTerminatedByReason, ReadPodsWaitingByReason}
	if !slices.Equal(tables, want) {
		t.Errorf("table reads = %q, want %q", tables, want)
	}
	for _, r := range []string{"", "pods", "deployment.podCount", "pods.byPhase", ReadIncidentsEarlierEpisodes, ReadIncidentsFiringElsewhere} {
		if IsKubernetesRead(r) || IsTableRead(r) || IsWorkloadRead(r) {
			t.Errorf("%q: IsKubernetesRead %v, IsTableRead %v, IsWorkloadRead %v; want false for all",
				r, IsKubernetesRead(r), IsTableRead(r), IsWorkloadRead(r))
		}
	}
}
