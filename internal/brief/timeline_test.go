package brief

import (
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/internal/playbook"
)

func timelineSection(t *testing.T, b Brief) string {
	t.Helper()
	out := render(t, b)
	_, rest, _ := strings.Cut(out, "\nTimeline:")
	rest, _, _ = strings.Cut(rest, "\nProcedure:")
	return "Timeline:" + rest
}

// TestTimelineState: a timeline that could not be read is never shown as
// "none", and one cut short says so above the events found.
func TestTimelineState(t *testing.T) {
	f := load(t, "worker-capacity")
	tl := []Event{{T: startsAt.Add(-time.Minute), Kind: "Normal", Object: "Deployment/demo-worker", Message: "ScalingReplicaSet: scaled up"}}
	build := func(state string, events []Event) Brief {
		b := Build(testAlert, events, f.pb, playbook.Evaluate(f.pb, f.ev), f.ev, f.cat)
		b.TimelineState = state
		return b
	}
	tests := []struct {
		name, state string
		events      []Event
		want        string
	}{
		{"complete, as today", "", tl,
			"Timeline: recorded event text, not verified against evidence\n- 10:04 UTC Normal Deployment/demo-worker: ScalingReplicaSet: scaled up\n"},
		{"complete and empty, as today", "", nil, "Timeline: none\n"},
		{"unavailable", TimelineUnavailable, nil,
			"Timeline: not available\nThe Kubernetes event list could not be read, so events are not shown.\n"},
		{"truncated with events", TimelineTruncated, tl,
			"Timeline: recorded event text, not verified against evidence\n" +
				"The timeline may be incomplete: the namespace held more than 2,000 events; the events found are shown.\n" +
				"- 10:04 UTC Normal Deployment/demo-worker: ScalingReplicaSet: scaled up\n"},
		{"truncated without events", TimelineTruncated, nil,
			"Timeline: none found\nThe timeline may be incomplete: the namespace held more than 2,000 events; the events found are shown.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := timelineSection(t, build(tt.state, tt.events)); got != tt.want {
				t.Errorf("timeline section:\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestValidateRejectsBadTimelineState(t *testing.T) {
	f := load(t, "worker-capacity")
	b := f.brief()
	b.TimelineState = "lost"
	if err := Validate(b); err == nil || !strings.Contains(err.Error(), "lost") {
		t.Errorf("unknown state: err = %v", err)
	}
	b = Build(testAlert, []Event{{T: startsAt, Kind: "Normal", Object: "Pod/x", Message: "m"}}, f.pb, playbook.Evaluate(f.pb, f.ev), f.ev, f.cat)
	b.TimelineState = TimelineUnavailable
	if err := Validate(b); err == nil {
		t.Error("an unavailable timeline with events was accepted")
	}
}
