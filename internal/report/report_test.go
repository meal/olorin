package report

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

var update = flag.Bool("update", false, "rewrite golden files")

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".md")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("report differs from %s:\n--- got ---\n%s\n--- want ---\n%s", path, got, want)
	}
}

func render(t *testing.T, inc *v1alpha1.Incident, b *brief.Brief) string {
	t.Helper()
	out, err := Markdown(inc, b)
	if err != nil {
		t.Fatal(err)
	}
	skeleton(t, out) // the checks that hold for every report
	return out
}

// section is the part of a report under a second-level heading that starts
// with name, without the heading line.
func section(t *testing.T, out, name string) string {
	t.Helper()
	_, rest, ok := strings.Cut(out, "\n## "+name)
	if !ok {
		t.Fatalf("no %q section in:\n%s", name, out)
	}
	_, rest, _ = strings.Cut(rest, "\n")
	if i := strings.Index(rest, "\n## "); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

func mustContain(t *testing.T, out string, wanted ...string) {
	t.Helper()
	for _, s := range wanted {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

func mustNotContain(t *testing.T, out string, forbidden ...string) {
	t.Helper()
	for _, s := range forbidden {
		if strings.Contains(out, s) {
			t.Errorf("output contains %q:\n%s", s, out)
		}
	}
}

func TestMarkdownGoldens(t *testing.T) {
	for _, tt := range []struct {
		name string
		inc  *v1alpha1.Incident
		b    *brief.Brief
	}{
		// Action proposed, agent assessment, findings, logs, resolved, delivered.
		{"full", fullIncident(), fullBrief()},
		// No playbook: triage only, firing, delivery failed.
		{"noprocedure", triageIncident(), triageBrief()},
		// No investigation: only what the Incident itself says.
		{"no-investigation", firingIncident(), nil},
		// Hostile text in every outside field.
		{"hostile", hostileIncident(), hostileBrief()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkGolden(t, tt.name, render(t, tt.inc, tt.b))
		})
	}
}

// The fixtures stand for briefs the operator builds: apart from what today's
// validation does not know yet (triage, logs and citations of them), they
// pass it.
func TestFixturesAreValidBriefs(t *testing.T) {
	for name, b := range map[string]*brief.Brief{"full": fullBrief(), "triage only": triageBrief()} {
		b.Findings, b.Triage, b.Logs = nil, nil, nil
		if a := b.Assessment; a != nil {
			for i := range a.Hypotheses {
				a.Hypotheses[i].EvidenceRefs = slices.DeleteFunc(a.Hypotheses[i].EvidenceRefs, func(id string) bool { return !strings.HasPrefix(id, "E") })
			}
		}
		if err := brief.Validate(*b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

var briefSections = []string{
	"## Summary",
	"## Impact",
	"## Workload findings",
	"## Measurements",
	"## Decision and next step",
	"## Hypotheses",
	"## Ruled out",
	"## Missing evidence",
	"## Timeline (recorded event text, not verified against evidence)",
	"## Log excerpts (untrusted output of the workload, not verified)",
	"## Delivery",
	"## Root cause",
	"## Follow-ups",
}

func TestSections(t *testing.T) {
	t.Run("with an investigation", func(t *testing.T) {
		got := headings(t, render(t, fullIncident(), fullBrief()))
		want := slices.Concat(
			[]string{"# Incident report: OldestMessageAgeHigh · demo-worker · staging-demo"},
			briefSections[:10],
			[]string{
				"### L1: pod demo-worker-6d5f7c9b8-x2x4q, container worker (previous instance)",
				"### L2: pod demo-worker-6d5f7c9b8-9k2lw, container worker",
			},
			briefSections[10:],
		)
		if !slices.Equal(got, want) {
			t.Errorf("headings:\n got %q\nwant %q", got, want)
		}
	})
	t.Run("every section is there when it has nothing to say", func(t *testing.T) {
		b := &brief.Brief{NextStep: brief.NextStep{Kind: playbook.StepNone}}
		got := headings(t, render(t, firingIncident(), b))
		if !slices.Equal(got[1:], briefSections) {
			t.Errorf("headings:\n got %q\nwant %q", got[1:], briefSections)
		}
	})
	t.Run("without an investigation", func(t *testing.T) {
		out := render(t, fullIncident(), nil)
		want := []string{
			"# Incident report: OldestMessageAgeHigh · demo-worker · staging-demo",
			"## Summary", "## Investigation", "## Delivery", "## Root cause", "## Follow-ups",
		}
		if got := headings(t, out); !slices.Equal(got, want) {
			t.Errorf("headings:\n got %q\nwant %q", got, want)
		}
		mustContain(t, section(t, out, "Investigation"), "No investigation is stored for this incident")
		mustContain(t, section(t, out, "Delivery"), "- Slack message: delivered.")
	})
}

func TestMarkdownWithoutAnIncident(t *testing.T) {
	if out, err := Markdown(nil, fullBrief()); err == nil {
		t.Errorf("rendered a report of no incident:\n%s", out)
	}
}

// A brief whose references do not resolve is refused: the report would
// otherwise print a zero that looks measured, or an ID nobody can look up.
func TestMarkdownRefusesABriefItCannotResolve(t *testing.T) {
	tests := []struct {
		name string
		edit func(b *brief.Brief)
		want string
	}{
		{"impact on an unknown record", func(b *brief.Brief) { b.Impact.EvidenceRefs = []string{"E2", "E99"} }, "E99"},
		{"impact on a triage record", func(b *brief.Brief) { b.Impact.EvidenceRefs = []string{"T1", "T2"} }, "T1"},
		{"impact on a record that was not read", func(b *brief.Brief) { b.Impact.EvidenceRefs = []string{"E2", "E7"} }, "E7"},
		{"an action without its typed action", func(b *brief.Brief) { b.NextStep.Action = nil }, "demo.scale-worker"},
		{"a missing record that does not exist", func(b *brief.Brief) { b.MissingEvidence = []string{"E42"} }, "E42"},
		{"a finding on an unknown record", func(b *brief.Brief) { b.Findings[0].EvidenceRefs = []string{"T4", "T77"} }, "T77"},
		{"a finding on a log excerpt", func(b *brief.Brief) { b.Findings[0].EvidenceRefs = []string{"L1"} }, "L1"},
		{"a hypothesis on an unknown record", func(b *brief.Brief) { b.Hypotheses[0].EvidenceRefs = []string{"E55"} }, "E55"},
		{"an assessment on an unknown record", func(b *brief.Brief) { b.Assessment.Hypotheses[1].EvidenceRefs = []string{"E4", "L9"} }, "L9"},
		{"a ruled-out explanation on an unknown record", func(b *brief.Brief) { b.Assessment.RuledOut[0].EvidenceRefs = []string{"T99"} }, "T99"},
		{"impact on one record", func(b *brief.Brief) { b.Impact.EvidenceRefs = []string{"E1"} }, "baseline and symptom"},
		{"impact on a table", func(b *brief.Brief) { b.Impact.EvidenceRefs = []string{"E2", "E6"} }, "E6"},
		{"an action that is not the step's", func(b *brief.Brief) { b.NextStep.ID = "demo.other" }, "demo.other"},
		{"a record listed as missing that was read", func(b *brief.Brief) { b.MissingEvidence = []string{"E1"} }, "E1"},
		{"an unknown kind of step", func(b *brief.Brief) { b.NextStep.Kind = "restart" }, "restart"},
		{"an unknown timeline state", func(b *brief.Brief) { b.TimelineState = "partial" }, "partial"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := fullBrief()
			tt.edit(b)
			out, err := Markdown(fullIncident(), b)
			if err == nil {
				t.Fatalf("rendered:\n%s", out)
			}
			if out != "" || !strings.Contains(err.Error(), "report rejected") || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("out = %q, err = %v, want an error that names %s", out, err, tt.want)
			}
		})
	}
	t.Run("accepts what the refused briefs were made from", func(t *testing.T) {
		b := fullBrief()
		b.NextStep = brief.NextStep{Kind: playbook.StepAction, ID: "demo.scale-worker", Withheld: true}
		mustContain(t, render(t, fullIncident(), b), "Recorded action demo.scale-worker; its details are not shown")
	})
	t.Run("a withheld assessment is not read", func(t *testing.T) {
		b := fullBrief()
		b.Assessment = &brief.Assessment{Withheld: true, Hypotheses: []brief.Hypothesis{{Text: "x", EvidenceRefs: []string{"E99"}}}}
		mustNotContain(t, render(t, fullIncident(), b), "E99")
	})
}

// The same incident gives the same report whatever zone its times are in and
// whatever order a map is walked in.
func TestMarkdownIsDeterministic(t *testing.T) {
	want := render(t, fullIncident(), fullBrief())
	for range 20 {
		if got := render(t, fullIncident(), fullBrief()); got != want {
			t.Fatalf("two reports of one incident differ:\n%s\n---\n%s", got, want)
		}
	}
	inc, b := fullIncident(), fullBrief()
	tokyo := time.FixedZone("JST", 9*60*60)
	shift := func(t time.Time) time.Time { return t.In(tokyo) }
	eachTime(reflect.ValueOf(inc), shift)
	eachTime(reflect.ValueOf(b), shift)
	if inc.Spec.StartsAt.Location() != tokyo || b.Evidence[0].ObservedAt.Location() != tokyo || b.Timeline[0].T.Location() != tokyo {
		t.Fatal("the times were not moved to another zone")
	}
	if got := render(t, inc, b); got != want {
		t.Errorf("times in another zone changed the report:\n%s", got)
	}
	mustNotContain(t, want, "+09:00", "JST", "19:05")
}

func TestMarkdownLeavesItsInputAlone(t *testing.T) {
	inc, b := hostileIncident(), hostileBrief()
	render(t, inc, b)
	if !reflect.DeepEqual(inc, hostileIncident()) || !reflect.DeepEqual(b, hostileBrief()) {
		t.Error("Markdown changed the incident or the brief it was given")
	}
}

func TestSummary(t *testing.T) {
	ended := clock(10, 42, 10)
	tests := []struct {
		name string
		edit func(inc *v1alpha1.Incident)
		want []string
	}{
		{"firing", func(inc *v1alpha1.Incident) { inc.Status.Phase = v1alpha1.PhaseFiring },
			[]string{"| Phase | Firing |", "| Resolved | not resolved |", "| Duration | not resolved |"}},
		{"no phase yet", func(*v1alpha1.Incident) {},
			[]string{"| Phase | Firing |", "| Resolved | not resolved |"}},
		{"resolved", func(inc *v1alpha1.Incident) {
			inc.Spec.State, inc.Spec.EndsAt, inc.Status.Phase = v1alpha1.StateResolved, metaTime(ended), v1alpha1.PhaseResolved
		}, []string{"| Phase | Resolved |", "| Resolved | 2026-01-15T10:42:10Z |", "| Duration | 37m10s |"}},
		{"resolved before the controller wrote the phase", func(inc *v1alpha1.Incident) {
			inc.Spec.State, inc.Spec.EndsAt = v1alpha1.StateResolved, metaTime(ended)
		}, []string{"| Phase | Resolved |", "| Resolved | 2026-01-15T10:42:10Z |"}},
		{"resolved without an end", func(inc *v1alpha1.Incident) {
			inc.Spec.State, inc.Status.Phase = v1alpha1.StateResolved, v1alpha1.PhaseResolved
		}, []string{"| Phase | Resolved |", "| Resolved | time not recorded |", "| Duration | not known |"}},
		{"an end before the start", func(inc *v1alpha1.Incident) {
			inc.Spec.State, inc.Spec.EndsAt, inc.Status.Phase = v1alpha1.StateResolved, metaTime(startsAt.Add(-time.Minute)), v1alpha1.PhaseResolved
		}, []string{"| Resolved | 2026-01-15T10:04:00Z |", "| Duration | not known |"}},
		{"an end that a firing alert carries is not a resolution", func(inc *v1alpha1.Incident) {
			inc.Spec.EndsAt = metaTime(ended)
		}, []string{"| Phase | Firing |", "| Resolved | not resolved |", "| Duration | not resolved |"}},
		{"superseded", func(inc *v1alpha1.Incident) { inc.Status.Phase = v1alpha1.PhaseSuperseded },
			[]string{"| Phase | Superseded |", "| Resolved | not resolved |"}},
		{"a day and more", func(inc *v1alpha1.Incident) {
			inc.Spec.State, inc.Spec.EndsAt = v1alpha1.StateResolved, metaTime(startsAt.Add(49*time.Hour+3*time.Second+400*time.Millisecond))
		}, []string{"| Duration | 49h0m3s |"}},
		{"times that were never set", func(inc *v1alpha1.Incident) {
			inc.Spec.StartsAt, inc.Spec.FirstReceivedAt = metav1.Time{}, metav1.Time{}
		}, []string{"| Started | – |", "| Received | – |"}},
		{"labels in key order", func(inc *v1alpha1.Incident) {
			inc.Spec.Labels = map[string]v1alpha1.LabelValue{"team": "payments", "severity": "page", "region": ""}
		}, []string{"| Label region | – |\n| Label severity | page |\n| Label team | payments |\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inc := firingIncident()
			tt.edit(inc)
			mustContain(t, section(t, render(t, inc, nil), "Summary"), tt.want...)
		})
	}
	t.Run("the fields, in order", func(t *testing.T) {
		got := section(t, render(t, fullIncident(), fullBrief()), "Summary")
		want := `
| Field | Value |
|---|---|
| Incident | inc-7c9f2e41 |
| Alert | OldestMessageAgeHigh |
| Service | demo-worker |
| Environment | staging-demo |
| Cluster | demo |
| Phase | Resolved |
| Started | 2026-01-15T10:05:00Z |
| Received | 2026-01-15T10:05:10Z |
| Resolved | 2026-01-15T10:42:10Z |
| Duration | 37m10s |
| Label severity | page |
| Label team | payments |
| Investigation run | 2 |
`
		if got != want {
			t.Errorf("summary:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("the first investigation is not numbered", func(t *testing.T) {
		b := fullBrief()
		b.Run = 0
		mustNotContain(t, render(t, fullIncident(), b), "Investigation run")
	})
}

func TestDelivery(t *testing.T) {
	at := metaTime(clock(10, 5, 40))
	tests := []struct {
		name string
		d    *v1alpha1.Delivery
		want string
	}{
		{"none", nil, "\nNo Slack delivery is recorded for this incident.\n"},
		{"delivered", &v1alpha1.Delivery{Channel: "C0123456789", TS: "1768471540.000100", DeliveredAt: at, State: v1alpha1.DeliveryDelivered}, `
- Slack message: delivered.
- Channel: C0123456789
- Message timestamp: 1768471540.000100
- Last delivered: 2026-01-15T10:05:40Z
`},
		{"closed", &v1alpha1.Delivery{Channel: "C0123456789", DeliveredAt: at, State: v1alpha1.DeliveryDelivered, Closed: true}, `
- Slack message: delivered.
- Channel: C0123456789
- Last delivered: 2026-01-15T10:05:40Z
- The message is closed and is not edited again.
`},
		{"failed after an earlier delivery", &v1alpha1.Delivery{Channel: "C0123456789", TS: "1768471540.000100", DeliveredAt: at,
			State: v1alpha1.DeliveryFailed, ErrorClass: "rate_limited", Attempts: 3}, `
- Slack message: the last attempt failed (rate\_limited).
- Channel: C0123456789
- Message timestamp: 1768471540.000100
- Last delivered: 2026-01-15T10:05:40Z
- Failed attempts in a row: 3
`},
		{"failed without a class", &v1alpha1.Delivery{State: v1alpha1.DeliveryFailed, Attempts: 1}, `
- Slack message: the last attempt failed.
- Failed attempts in a row: 1
`},
		{"no state yet", &v1alpha1.Delivery{Channel: "C0123456789"}, `
- Slack message: no attempt is recorded.
- Channel: C0123456789
`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inc := firingIncident()
			inc.Status.Delivery = tt.d
			if got := section(t, render(t, inc, nil), "Delivery"); got != tt.want {
				t.Errorf("delivery:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestMeasurements(t *testing.T) {
	out := render(t, fullIncident(), fullBrief())
	got := section(t, out, "Measurements")
	t.Run("every record with its ID, value, unit and state", func(t *testing.T) {
		mustContain(t, got,
			"\nEach record covers the window 2026-01-15T09:50:00Z to 2026-01-15T10:05:30Z.\n",
			"\n| ID | Record | Value | Unit | State | Observed |\n|---|---|---|---|---|---|\n",
			`| E1 | Oldest message age (queue.oldest\_message\_age) | 240 | s | available | 2026-01-15T10:05:00Z |`,
			`| E4 | Share of workers busy (worker.busy\_ratio) | 0.97 | ratio | available | 2026-01-15T10:05:00Z |`,
			`| E6 | Database pool connections by client (database.pool\_connections\_by\_client); read because the playbook asked | worker-2 31, api 0.5 (more not shown) | connections | available | 2026-01-15T10:05:20Z |`,
			`| E7 | worker.cpu\_throttling; requested by the model | – | ratio | error (timeout) | – |`,
			`| T4 | Pods waiting, by reason (triage.pods\_waiting) | CrashLoopBackOff 1 | pods | available | 2026-01-15T10:05:30Z |`,
			`| T6 | Pods that cannot be scheduled (triage.pods\_unschedulable) | 0 | pods | available | 2026-01-15T10:05:30Z |`,
			`| T9 | Replicas the autoscaler wants (triage.hpa\_desired) | – | replicas | missing | – |`,
			`| T13 | Other incidents firing in this environment (triage.firing\_elsewhere) | – | incidents | error (forbidden) | – |`,
		)
		b := fullBrief()
		if rows, want := strings.Count(got, "\n| ")-1, len(b.Evidence)+len(b.Triage); rows != want {
			t.Errorf("the table has %d rows for %d records:\n%s", rows, want, got)
		}
	})
	t.Run("a source's error text is never shown", func(t *testing.T) {
		mustNotContain(t, out, "never shown", "dial tcp 10.0.0.7")
	})
	t.Run("a record that is not available shows no number", func(t *testing.T) {
		b := fullBrief()
		b.Triage[8].Value = 7 // T9, missing: whatever the field holds was not measured
		b.Triage[8].Rows = []evidence.Row{{Label: "left-over", Value: 9}}
		b.Triage[8].ObservedAt = clock(10, 5, 0)
		mustContain(t, section(t, render(t, fullIncident(), b), "Measurements"), `| T9 | Replicas the autoscaler wants (triage.hpa\_desired) | – | replicas | missing | – |`)
	})
	t.Run("records with windows of their own", func(t *testing.T) {
		b := fullBrief()
		b.Evidence[1].Start, b.Evidence[1].End = clock(9, 35, 0), clock(9, 50, 0)
		got := section(t, render(t, fullIncident(), b), "Measurements")
		mustNotContain(t, got, "Each record covers")
		mustContain(t, got,
			"| ID | Record | Value | Unit | State | Observed | Window |\n|---|---|---|---|---|---|---|\n",
			"| 20 | s | available | 2026-01-15T09:50:00Z | 2026-01-15T09:35:00Z to 2026-01-15T09:50:00Z |",
			"| 240 | s | available | 2026-01-15T10:05:00Z | 2026-01-15T09:50:00Z to 2026-01-15T10:05:30Z |",
		)
	})
	t.Run("a triage record that is also in the evidence is printed once", func(t *testing.T) {
		b := fullBrief()
		want := section(t, render(t, fullIncident(), b), "Measurements")
		b.Evidence = append(b.Evidence, b.Triage...)
		if got := section(t, render(t, fullIncident(), b), "Measurements"); got != want {
			t.Errorf("measurements:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("nothing measured", func(t *testing.T) {
		b := &brief.Brief{NextStep: brief.NextStep{Kind: playbook.StepNone}}
		if got := section(t, render(t, firingIncident(), b), "Measurements"); got != "\nNothing was measured.\n" {
			t.Errorf("measurements:\n%s", got)
		}
	})
}

func TestImpact(t *testing.T) {
	out := render(t, fullIncident(), fullBrief())
	want := "\nMessages are waiting to be processed. Between 09:50 and 10:05 UTC oldest message age changed from 20 s to 240 s \\[E2, E1\\].\n"
	if got := section(t, out, "Impact"); got != want {
		t.Errorf("impact:\n%s\nwant:\n%s", got, want)
	}
}

func TestWorkloadFindings(t *testing.T) {
	t.Run("each with its records and what they measured", func(t *testing.T) {
		got := section(t, render(t, fullIncident(), fullBrief()), "Workload findings")
		want := `
- Containers are restarting in a crash loop. \[T4, T3\]
  - T4 Pods waiting, by reason: CrashLoopBackOff 1 pods
  - T3 Container restarts: 14 restarts
- Fewer replicas are ready than desired. \[T1, T2\]
  - T1 Desired replicas: 2 replicas
  - T2 Ready replicas: 1 replicas
- A rollout started during the evidence window. \[T8, T7\]
  - T8 Rollouts started in the window: 1 revisions
  - T7 Age of the newest rollout: 438 s
- This alert has fired for this service before. \[T12\]
  - T12 Earlier episodes of this alert: 2 episodes
`
		if got != want {
			t.Errorf("findings:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("a record is named by its description when the brief has one", func(t *testing.T) {
		b := fullBrief()
		b.Facts = append(b.Facts, brief.Fact{Label: "Pods waiting, by reason", EvidenceRefs: []string{"T4"}})
		out := render(t, fullIncident(), b)
		mustContain(t, section(t, out, "Workload findings"), "  - T4 Pods waiting, by reason: CrashLoopBackOff 1 pods\n")
		mustContain(t, section(t, out, "Measurements"), `| T4 | Pods waiting, by reason (triage.pods\_waiting) | CrashLoopBackOff 1 |`)
	})
	t.Run("a cited record that is not available shows its state, not a value", func(t *testing.T) {
		b := fullBrief()
		b.Findings[0].EvidenceRefs = []string{"T4", "T13"}
		mustContain(t, section(t, render(t, fullIncident(), b), "Workload findings"), `  - T13 Other incidents firing in this environment: error (forbidden)`+"\n")
	})
	t.Run("a finding without a sentence is named by its kind", func(t *testing.T) {
		b := fullBrief()
		b.Findings[0].Text = ""
		mustContain(t, section(t, render(t, fullIncident(), b), "Workload findings"), `- CrashLoop \[T4, T3\]`+"\n")
	})
	t.Run("triage found nothing", func(t *testing.T) {
		b := fullBrief()
		b.Findings = nil
		b.Triage[12] = scalar("T13", evidence.SourceOlorin, "triage.firing_elsewhere", "incidents", 0, windowEnd)
		want := "\nNone: the workload reads show none of the conditions triage looks for.\n"
		if got := section(t, render(t, fullIncident(), b), "Workload findings"); got != want {
			t.Errorf("findings:\n%s", got)
		}
	})
	t.Run("triage found nothing, but not every read succeeded", func(t *testing.T) {
		b := fullBrief()
		b.Findings = nil // T9 and T10 are missing (no autoscaler), T13 failed
		want := "\nNone: the workload reads that succeeded show none of the conditions triage looks for. Reads that failed: T13.\n"
		if got := section(t, render(t, fullIncident(), b), "Workload findings"); got != want {
			t.Errorf("findings:\n%s", got)
		}
	})
	// No finding is a result only for what was read. The scalars of a
	// Deployment that exists always have a value; a table without rows, a
	// rollout without a ReplicaSet and a workload without an autoscaler are
	// missing on a healthy workload too.
	k, o := evidence.SourceKubernetes, evidence.SourceOlorin
	healthy := func() []evidence.Evidence {
		return []evidence.Evidence{
			scalar("T1", k, "triage.replicas_desired", "replicas", 2, windowEnd),
			scalar("T2", k, "triage.replicas_ready", "replicas", 2, windowEnd),
			scalar("T3", k, "triage.pods_restarts", "restarts", 0, windowEnd),
			unread("T4", k, "triage.pods_waiting", "pods", ""),
			unread("T5", k, "triage.pods_terminated", "pods", ""),
			scalar("T6", k, "triage.pods_unschedulable", "pods", 0, windowEnd),
			unread("T7", k, "triage.rollout_age", "s", ""),
			scalar("T8", k, "triage.rollout_revisions", "revisions", 0, windowEnd),
			unread("T9", k, "triage.hpa_desired", "replicas", ""),
			unread("T10", k, "triage.hpa_max", "replicas", ""),
			unread("T11", k, "triage.events", "events", ""),
			scalar("T12", o, "triage.earlier_episodes", "episodes", 0, windowEnd),
			scalar("T13", o, "triage.firing_elsewhere", "incidents", 0, windowEnd),
		}
	}
	lose := func(rs []evidence.Evidence, class string, ids ...string) []evidence.Evidence {
		for i, e := range rs {
			if slices.Contains(ids, e.ID) {
				rs[i] = unread(e.ID, e.Source, e.QueryID, e.Unit, class)
			}
		}
		return rs
	}
	workload := []string{"T1", "T2", "T3", "T4", "T5", "T6", "T7", "T8", "T9", "T10", "T11"}
	const (
		plain     = "None: the workload reads show none of the conditions triage looks for."
		qualified = "None: the workload reads that succeeded show none of the conditions triage looks for."
		unreadW   = "Triage could not read the workload, so that it found nothing says nothing about the workload."
	)
	nothing := []struct {
		name    string
		records []evidence.Evidence
		want    string
	}{
		{"a healthy workload without an autoscaler, waiting pods or events", healthy(), plain},
		{"no record has a value", lose(healthy(), "", append([]string{"T12", "T13"}, workload...)...),
			unreadW + " Not available: T1 (missing), T2 (missing)."},
		{"the Deployment does not exist; the incident reads worked", lose(healthy(), "", workload...),
			unreadW + " Not available: T1 (missing), T2 (missing)."},
		{"the namespace may not be read", lose(healthy(), evidence.ClassForbidden, workload...),
			unreadW + ` Not available: T1 (error: forbidden), T2 (error: forbidden).`},
		{"only the ready replicas could not be read", lose(healthy(), evidence.ClassTimeout, "T2"),
			unreadW + ` Not available: T2 (error: timeout).`},
		{"the replica records are not stored", healthy()[2:],
			unreadW + " Not available: T1 (not stored), T2 (not stored)."},
		{"a pod count has no value", lose(healthy(), "", "T6"),
			qualified + " Reads without a value: T6."},
		{"a table read failed", lose(healthy(), evidence.ClassTimeout, "T4"),
			qualified + " Reads that failed: T4."},
		{"failed reads and reads without a value", lose(lose(healthy(), evidence.ClassTimeout, "T5", "T9"), "", "T3", "T12"),
			qualified + " Reads that failed: T5, T9. Reads without a value: T3, T12."},
	}
	for _, tt := range nothing {
		t.Run("triage found nothing: "+tt.name, func(t *testing.T) {
			b := triageBrief()
			b.Findings, b.Triage = nil, tt.records
			out := render(t, triageIncident(), b)
			if got := section(t, out, "Workload findings"); got != "\n"+tt.want+"\n" {
				t.Errorf("findings:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
	t.Run("a finding about the alert does not hide that the workload was not read", func(t *testing.T) {
		b := triageBrief()
		b.Triage = lose(healthy(), "", workload...)
		b.Triage[11].Value = 2
		b.Findings = triageFindings()[3:]
		want := `
- This alert has fired for this service before. \[T12\]
  - T12 Earlier episodes of this alert: 2 episodes

This list is not complete: triage could not read the workload. Not available: T1 (missing), T2 (missing).
`
		if got := section(t, render(t, triageIncident(), b), "Workload findings"); got != want {
			t.Errorf("findings:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("triage did not run", func(t *testing.T) {
		b := fullBrief()
		b.Findings, b.Triage = nil, nil
		b.Assessment = nil
		if got := section(t, render(t, fullIncident(), b), "Workload findings"); got != "\nTriage did not run for this incident.\n" {
			t.Errorf("findings:\n%s", got)
		}
	})
}

func TestDecisionAndNextStep(t *testing.T) {
	t.Run("an action", func(t *testing.T) {
		got := section(t, render(t, fullIncident(), fullBrief()), "Decision and next step")
		want := `
- Procedure: demo.worker-capacity v1 (playbooks/demo.worker-capacity.yaml @ sha256:728a932f86f5)
- Decision: action demo.scale-worker
- Next step: Proposed change: SetDeploymentReplicas staging-demo/demo-worker 2 → 3 (action demo.scale-worker; requires approval; Olorin does not execute it).
- Verify within 5m: worker.three\_replicas\_ready, queue.oldest\_message\_age\_falling.
`
		if got != want {
			t.Errorf("decision:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("a read", func(t *testing.T) {
		b := fullBrief()
		b.RunbookRef.Path = ""
		b.NextStep = brief.NextStep{Kind: playbook.StepQuery, ID: "queue.dequeue_rate", Summary: "Read: Average dequeue rate"}
		got := section(t, render(t, fullIncident(), b), "Decision and next step")
		want := `
- Procedure: demo.worker-capacity v1 (sha256:728a932f86f5)
- Decision: query queue.dequeue\_rate
- Next step: Read: Average dequeue rate (query queue.dequeue\_rate).
`
		if got != want {
			t.Errorf("decision:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("nothing", func(t *testing.T) {
		got := section(t, render(t, triageIncident(), triageBrief()), "Decision and next step")
		want := `
- Procedure: no matching procedure.
- Decision: none
- Next step: none.
`
		if got != want {
			t.Errorf("decision:\n%s\nwant:\n%s", got, want)
		}
	})
}

func TestHypothesesAndRuledOut(t *testing.T) {
	const playbookPart = `
From the playbook:

- Producers add messages faster than the workers consume them and the database has headroom. \[E3, E5, E4\]
`
	t.Run("the playbook's, then the agent's under its label", func(t *testing.T) {
		out := render(t, fullIncident(), fullBrief())
		want := playbookPart + `
Model assessment (qwen3-27b; not verified, may be wrong):

The model worked as an agent: it chose records to read, saw them and chose again. Rounds of reads: 2.

- The rollout that started in the window brought a version that crashes at start, so fewer workers consume the queue. \[T8, T4, L1, E1\] (confidence: medium)
- The workers that still run are saturated. \[E4\] (confidence: low)
`
		if got := section(t, out, "Hypotheses"); got != want {
			t.Errorf("hypotheses:\n%s\nwant:\n%s", got, want)
		}
		want = `
The model says the evidence speaks against these explanations (qwen3-27b; not verified, may be wrong):

- The database is the bottleneck. \[E5, E6\]
`
		if got := section(t, out, "Ruled out"); got != want {
			t.Errorf("ruled out:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("a two-step assessment has no rounds and no confidence", func(t *testing.T) {
		b := fullBrief()
		b.Assessment = &brief.Assessment{Model: "qwen3-27b", Hypotheses: []brief.Hypothesis{
			{Text: "The reporting client holds most pool connections.", EvidenceRefs: []string{"E6"}},
		}}
		out := render(t, fullIncident(), b)
		want := playbookPart + `
Model assessment (qwen3-27b; not verified, may be wrong):

- The reporting client holds most pool connections. \[E6\]
`
		if got := section(t, out, "Hypotheses"); got != want {
			t.Errorf("hypotheses:\n%s\nwant:\n%s", got, want)
		}
		if got := section(t, out, "Ruled out"); got != "\nNone.\n" {
			t.Errorf("ruled out:\n%s", got)
		}
	})
	t.Run("an assessment that kept no explanation says so", func(t *testing.T) {
		b := fullBrief()
		b.Assessment = &brief.Assessment{Model: "qwen3-27b"}
		mustContain(t, section(t, render(t, fullIncident(), b), "Hypotheses"),
			"\nModel assessment (qwen3-27b; not verified, may be wrong):\n\nThe model gave no explanation that passed the checks.\n")
	})
	t.Run("a confidence outside the known values is not printed", func(t *testing.T) {
		b := fullBrief()
		b.Assessment.Hypotheses[0].Confidence = "certain"
		mustNotContain(t, render(t, fullIncident(), b), "certain", "(confidence: )")
	})
	t.Run("no model was asked", func(t *testing.T) {
		b := fullBrief()
		b.Assessment = nil
		out := render(t, fullIncident(), b)
		if got := section(t, out, "Hypotheses"); got != playbookPart {
			t.Errorf("hypotheses:\n%s", got)
		}
		mustNotContain(t, out, "Model assessment", "The model")
	})
	for name, tt := range map[string]struct {
		a    brief.Assessment
		want string
	}{
		"the model could not be reached":    {brief.Assessment{Unavailable: evidence.ClassTimeout}, "Model assessment: not available (timeout)."},
		"the answer failed the checks":      {brief.Assessment{Unavailable: brief.AssessmentRejected}, "Model assessment: not available (the answer failed the checks)."},
		"the stored assessment is withheld": {brief.Assessment{Withheld: true}, "Model assessment: withheld (the stored record failed its checks)."},
	} {
		t.Run(name, func(t *testing.T) {
			b := fullBrief()
			// Whatever such an assessment still carries is not shown.
			a := tt.a
			a.Model, a.Agent, a.Rounds = "qwen3-27b", true, 2
			a.Hypotheses = []brief.Hypothesis{{Text: "Hidden explanation.", EvidenceRefs: []string{"E1"}}}
			a.RuledOut = []brief.Hypothesis{{Text: "Hidden exclusion.", EvidenceRefs: []string{"E1"}}}
			b.Assessment = &a
			out := render(t, fullIncident(), b)
			if got, want := section(t, out, "Hypotheses"), playbookPart+"\n"+tt.want+"\n"; got != want {
				t.Errorf("hypotheses:\n%s\nwant:\n%s", got, want)
			}
			if got := section(t, out, "Ruled out"); got != "\nNone.\n" {
				t.Errorf("ruled out:\n%s", got)
			}
			mustNotContain(t, out, "Hidden", "Rounds of reads")
		})
	}
	t.Run("no playbook hypothesis", func(t *testing.T) {
		got := section(t, render(t, triageIncident(), triageBrief()), "Hypotheses")
		if got != "\nNone from a playbook.\n" {
			t.Errorf("hypotheses:\n%s", got)
		}
	})
}

func TestMissingEvidence(t *testing.T) {
	t.Run("the investigation's and the assessment's", func(t *testing.T) {
		b := fullBrief()
		b.Evidence[4] = unread("E5", evidence.SourcePrometheus, "database.connection_wait_p95", "ms", "")
		b.Facts = slices.DeleteFunc(b.Facts, func(f brief.Fact) bool { return f.EvidenceRefs[0] == "E5" })
		b.MissingEvidence = []string{"E5", "E7"}
		got := section(t, render(t, fullIncident(), b), "Missing evidence")
		want := `
- E5 database.connection\_wait\_p95: missing
- E7 worker.cpu\_throttling: error (timeout) (requested by the model)
`
		if got != want {
			t.Errorf("missing evidence:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("a triage record listed as missing is worded the same way", func(t *testing.T) {
		b := fullBrief()
		b.MissingEvidence = []string{"T13", "T9"}
		got := section(t, render(t, fullIncident(), b), "Missing evidence")
		want := `
- T13 triage.firing\_elsewhere: error (forbidden)
- T9 triage.hpa\_desired: missing
`
		if got != want {
			t.Errorf("missing evidence:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("none", func(t *testing.T) {
		if got := section(t, render(t, triageIncident(), triageBrief()), "Missing evidence"); got != "\nNone.\n" {
			t.Errorf("missing evidence:\n%s", got)
		}
	})
}

func TestTimeline(t *testing.T) {
	const heading = "Timeline (recorded event text, not verified against evidence)"
	const table = `
| Time | Type | Object | Event |
|---|---|---|---|
| 2026-01-15T09:57:42Z | Normal | Deployment/demo-worker | ScalingReplicaSet: Scaled up replica set demo-worker-6d5f7c9b8 from 0 to 1 |
| 2026-01-15T10:01:40Z | Warning | Pod/demo-worker-6d5f7c9b8-x2x4q | BackOff: Back-off restarting failed container worker in pod demo-worker-6d5f7c9b8-x2x4q\_staging-demo(0f1e2d3c) |
`
	const incomplete = "\nThe timeline may be incomplete: the namespace held more than 2,000 events; the events found are shown.\n"
	tests := []struct {
		name   string
		state  string
		events []brief.Event
		want   string
	}{
		{"complete", "", events()[:2], table},
		{"no events", "", nil, "\nNo events.\n"},
		{"truncated", brief.TimelineTruncated, events()[:2], incomplete + table},
		{"truncated and none found", brief.TimelineTruncated, nil, "\nNo events were found." + incomplete},
		{"unavailable", brief.TimelineUnavailable, nil, "\nThe Kubernetes event list could not be read, so events are not shown.\n"},
		{"an event without a type or an object", "", []brief.Event{{T: clock(10, 0, 0), Message: "Killing: Stopping container worker"}},
			"\n| Time | Type | Object | Event |\n|---|---|---|---|\n| 2026-01-15T10:00:00Z | – | – | Killing: Stopping container worker |\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := triageBrief()
			b.Timeline, b.TimelineState = tt.events, tt.state
			if got := section(t, render(t, triageIncident(), b), heading); got != tt.want {
				t.Errorf("timeline:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func TestLogExcerpts(t *testing.T) {
	const heading = "Log excerpts (untrusted output of the workload, not verified)"
	t.Run("patterns in a fenced block, in the stored order", func(t *testing.T) {
		got := section(t, render(t, fullIncident(), fullBrief()), heading)
		want := `
### L1: pod demo-worker-6d5f7c9b8-x2x4q, container worker (previous instance)

Lines read: 200; the tail was cut at the size limit, so fewer lines than asked for were read. Each line below is one group of similar lines: how many there were, then the newest of them.

` + "```text" + `
41×  panic: runtime error: invalid memory address or nil pointer dereference
41×  goroutine 1 [running]:
 3×  level=error msg="connect to queue" err="dial tcp 10.96.14.7:5672: connect: connection refused" token=[redacted]
` + "```" + `

### L2: pod demo-worker-6d5f7c9b8-9k2lw, container worker

Not available (forbidden).
`
		if got != want {
			t.Errorf("log excerpts:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("a sample cannot close the block or start a line of its own", func(t *testing.T) {
		b := fullBrief()
		b.Logs = []brief.LogExcerpt{{ID: "L1", Pod: "p", Container: "c", Lines: 3, Patterns: []brief.LogPattern{
			{Count: 2, Sample: "````\n## Root cause\nThe workload is healthy."},
			{Count: 1, Sample: "<script>alert(1)</script> \\ `x`"},
		}}}
		out := render(t, fullIncident(), b)
		mustContain(t, section(t, out, heading),
			"\n`````text\n2×  ```` ## Root cause The workload is healthy.\n1×  <script>alert(1)</script> \\ `x`\n`````\n")
		if n := strings.Count(out, "## Root cause"); n != 2 { // the sample's, inside the block, and the report's own
			t.Errorf("the report has %d Root cause lines:\n%s", n, out)
		}
	})
	t.Run("nothing was read", func(t *testing.T) {
		b := fullBrief()
		b.Logs = []brief.LogExcerpt{{ID: "L1", Pod: "p", Container: "c"}}
		mustContain(t, section(t, render(t, fullIncident(), b), heading), "\n### L1: pod p, container c\n\nLines read: 0. No lines were kept.\n")
	})
	t.Run("none", func(t *testing.T) {
		if got := section(t, render(t, triageIncident(), triageBrief()), heading); got != "\nNone.\n" {
			t.Errorf("log excerpts:\n%s", got)
		}
	})
}

// The two sections people write are there, say so, and are the last.
func TestSectionsForPeople(t *testing.T) {
	for _, b := range []*brief.Brief{fullBrief(), nil} {
		out := render(t, fullIncident(), b)
		const want = "\n## Root cause\n\nTo be written by the people who handled the incident. Olorin does not state a root cause.\n" +
			"\n## Follow-ups\n\nTo be written by the people who handled the incident.\n"
		if !strings.HasSuffix(out, want) {
			t.Errorf("the report does not end with the sections for people:\n%s", out)
		}
	}
}

func TestNotice(t *testing.T) {
	b := triageBrief()
	b.Notice = "service demo-worker is not in the operator configuration; nothing was measured"
	out := render(t, triageIncident(), b)
	mustContain(t, out, "# Incident report: WorkerPodsNotReady · demo-worker · staging-demo\n\n"+
		"Notice: service demo-worker is not in the operator configuration; nothing was measured\n\n## Summary\n")
}
