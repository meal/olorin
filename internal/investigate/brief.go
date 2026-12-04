package investigate

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

// ErrNoInvestigation means the Incident has no stored investigation yet.
var ErrNoInvestigation = errors.New("incident has no investigation yet")

// LiveExecutionNote words the line saying a proposed change is not executed.
const LiveExecutionNote = "Olorin does not execute it"

// Brief rebuilds the brief from the stored record. The stored decision is
// what is printed; at equal revisions it is only cross-checked against the
// stored evidence (checkDecision). When the playbook or the
// catalogue on disk is not the one the record was made with, the brief says
// so and shows the recorded measurements and decision kind, but no action
// details and no verification list.
func Brief(inc *v1alpha1.Incident, k *Knowledge) (brief.Brief, error) {
	inv := inc.Status.Investigation
	if inv == nil {
		return brief.Brief{}, ErrNoInvestigation
	}
	alert := alertOf(inc, inv)
	tl := timelineOf(inv)
	tlState, err := timelineStateOf(inv.TimelineState)
	if err != nil {
		return brief.Brief{}, err
	}
	cat := k.Catalog

	var b brief.Brief
	switch inv.Outcome {
	case v1alpha1.OutcomeNoTarget:
		b = brief.Build(alert, tl, nil, playbook.Decision{}, nil, cat)
		b.Notice = fmt.Sprintf("service %s is not in the operator configuration; nothing was measured", kube.Printable(inc.Spec.Service))
		b.Impact = brief.Fact{Label: brief.ImpactNothingMeasured}
	case v1alpha1.OutcomeNoProcedure:
		b = brief.Build(alert, tl, nil, playbook.Decision{}, nil, cat)
	case v1alpha1.OutcomeComplete, v1alpha1.OutcomePartial:
		var err error
		if b, err = recorded(inc, inv, alert, tl, k); err != nil {
			return brief.Brief{}, err
		}
	default:
		return brief.Brief{}, fmt.Errorf("stored investigation has unknown outcome %q", inv.Outcome)
	}
	b.ExecutionNote = LiveExecutionNote
	b.TimelineState = tlState
	return b, nil
}

// timelineStateOf maps a stored timeline state to the brief's. A record
// written before the field existed has none and renders as complete.
func timelineStateOf(s v1alpha1.TimelineState) (string, error) {
	switch s {
	case "", v1alpha1.TimelineComplete:
		return "", nil
	case v1alpha1.TimelineTruncated:
		return brief.TimelineTruncated, nil
	case v1alpha1.TimelineUnavailable:
		return brief.TimelineUnavailable, nil
	}
	return "", fmt.Errorf("stored investigation has unknown timeline state %q", s)
}

// alertOf is the brief's alert. Text that came with the alert is cleaned
// like event text: a control or bidi character becomes a space.
func alertOf(inc *v1alpha1.Incident, inv *v1alpha1.Investigation) brief.Alert {
	a := brief.Alert{
		Alertname: kube.Printable(inc.Spec.AlertName), Service: kube.Printable(inc.Spec.Service),
		Environment: kube.Printable(inc.Spec.Environment), Fingerprint: kube.Printable(inc.Spec.Fingerprint),
		Status:   string(inc.Spec.State),
		StartsAt: inc.Spec.StartsAt.Time, ReceivedAt: inv.CompletedAt.Time,
	}
	if inc.Spec.State == v1alpha1.StateResolved {
		a.Status = brief.StatusResolved
		if inc.Spec.EndsAt != nil {
			a.EndsAt = inc.Spec.EndsAt.Time
		}
	}
	if inv.Target != nil {
		a.Namespace = inv.Target.Namespace
	}
	if inv.Window != nil {
		a.ReceivedAt = inv.Window.End.Time
	}
	return a
}

func timelineOf(inv *v1alpha1.Investigation) []brief.Event {
	out := make([]brief.Event, 0, len(inv.Timeline))
	for _, e := range inv.Timeline {
		msg := e.Message
		if e.Reason != "" {
			msg = e.Reason + ": " + e.Message
		}
		out = append(out, brief.Event{T: e.Time.Time, Kind: e.Type, Object: e.Object, Message: msg})
	}
	return out
}

// recorded builds the brief of an investigation that read evidence.
func recorded(inc *v1alpha1.Incident, inv *v1alpha1.Investigation, alert brief.Alert, tl []brief.Event, k *Knowledge) (brief.Brief, error) {
	if inv.Playbook == nil || inv.Decision == nil {
		return brief.Brief{}, fmt.Errorf("stored %s investigation lacks its playbook or decision", inv.Outcome)
	}
	ev, err := evidenceOf(inv)
	if err != nil {
		return brief.Brief{}, err
	}
	d, err := decisionOf(inv.Decision)
	if err != nil {
		return brief.Brief{}, err
	}

	var current *playbook.Playbook
	for _, pb := range k.Playbooks {
		if pb.ID == inv.Playbook.ID {
			current = pb
		}
	}
	if current != nil && current.Revision == inv.Playbook.Revision && inv.CatalogRevision == k.Catalog.Revision() {
		if err := checkDecision(current, ev, inv.Decision); err != nil {
			return brief.Brief{}, err
		}
		pb := *current
		pb.Path = filepath.ToSlash(pb.Path)
		if inv.Decision.FailedCondition != "" {
			for i := range pb.Conditions {
				if pb.Conditions[i].Evidence == inv.Decision.FailedCondition {
					d.FailedCondition = &pb.Conditions[i]
				}
			}
			if d.FailedCondition == nil {
				return brief.Brief{}, fmt.Errorf("stored failed condition %q is not a condition of playbook %s", inv.Decision.FailedCondition, pb.ID)
			}
		}
		return brief.Build(alert, tl, &pb, d, ev, k.Catalog), nil
	}

	// The procedure on disk is not the one that was evaluated: nothing of it
	// may be printed.
	b := brief.Build(alert, tl, nil, playbook.Decision{}, ev, k.Catalog)
	b.Notice = changedNotice(inv, current, k)
	b.Impact = brief.Fact{Label: brief.ImpactWithheld}
	b.RunbookRef = &brief.RunbookRef{ID: inv.Playbook.ID, Version: int(inv.Playbook.Version), Revision: inv.Playbook.Revision}
	b.MissingEvidence = d.Missing
	if d.Hypothesis != "" {
		b.Hypotheses = []brief.Hypothesis{{Text: d.Hypothesis}}
	}
	switch d.Kind {
	case playbook.StepAction:
		b.NextStep = brief.NextStep{Kind: d.Kind, ID: d.ActionID, Withheld: true}
	case playbook.StepQuery:
		b.NextStep = brief.NextStep{Kind: d.Kind, ID: d.QueryID, Summary: "Read: " + brief.Describe(k.Catalog, d.QueryID)}
	}
	return b, nil
}

func changedNotice(inv *v1alpha1.Investigation, current *playbook.Playbook, k *Knowledge) string {
	if current == nil {
		return fmt.Sprintf("playbook %s (revision %s when investigated) is no longer present; catalogue revision %s when investigated, %s now. "+
			"Recorded measurements are shown; the procedure's details are not.",
			inv.Playbook.ID, inv.Playbook.Revision, inv.CatalogRevision, k.Catalog.Revision())
	}
	return fmt.Sprintf("the procedure changed after this incident was investigated: playbook %s revision %s when investigated, %s now; "+
		"catalogue revision %s when investigated, %s now. Recorded measurements are shown; the procedure's details are not.",
		inv.Playbook.ID, inv.Playbook.Revision, current.Revision, inv.CatalogRevision, k.Catalog.Revision())
}

func decisionOf(r *v1alpha1.DecisionRecord) (playbook.Decision, error) {
	d := playbook.Decision{
		Kind: playbook.StepKind(r.Kind), ActionID: r.ActionID, QueryID: r.QueryID,
		Hypothesis: r.Hypothesis, Missing: r.Missing,
	}
	switch d.Kind {
	case playbook.StepAction, playbook.StepQuery, playbook.StepNone:
		return d, nil
	}
	return playbook.Decision{}, fmt.Errorf("stored decision has unknown kind %q", r.Kind)
}

// rowsOf checks and converts the rows of a stored table record.
func rowsOf(r v1alpha1.EvidenceRecord) ([]evidence.Row, error) {
	if len(r.Rows) > evidence.MaxRows {
		return nil, fmt.Errorf("evidence %s has %d rows, at most %d are stored", r.ID, len(r.Rows), evidence.MaxRows)
	}
	rows := make([]evidence.Row, 0, len(r.Rows))
	for _, row := range r.Rows {
		v, err := finite(row.Value)
		if err != nil {
			return nil, fmt.Errorf("evidence %s row %q has value %q, which is not a finite number", r.ID, row.Label, row.Value)
		}
		if !evidence.ValidLabel(row.Label) {
			return nil, fmt.Errorf("evidence %s has a row label %q that is empty, longer than %d bytes or has characters outside %s",
				r.ID, row.Label, evidence.MaxLabel, evidence.LabelChars)
		}
		rows = append(rows, evidence.Row{Label: row.Label, Value: v})
	}
	return rows, nil
}

// finite parses a stored number, refusing NaN and ±Inf.
func finite(s string) (float64, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("not a finite number")
	}
	return v, nil
}

func evidenceOf(inv *v1alpha1.Investigation) ([]evidence.Evidence, error) {
	if len(inv.Evidence) > 0 && inv.Window == nil {
		return nil, errors.New("stored investigation has evidence but no window")
	}
	out := make([]evidence.Evidence, 0, len(inv.Evidence))
	for _, r := range inv.Evidence {
		e := evidence.Evidence{
			ID: r.ID, Source: r.Source, QueryID: r.QueryID, Unit: r.Unit, State: evidence.State(r.State),
			Start: inv.Window.Start.Time, End: inv.Window.End.Time,
		}
		switch r.Source {
		case evidence.SourcePrometheus:
			e.Link = "prometheus:" + r.QueryID
		case evidence.SourceKubernetes:
			if inv.Target == nil {
				return nil, fmt.Errorf("evidence %s is from kubernetes but the investigation has no target", r.ID)
			}
			e.Link = "kubernetes:deployments/" + inv.Target.Namespace + "/" + inv.Target.Deployment
		default:
			return nil, fmt.Errorf("evidence %s has unknown source %q", r.ID, r.Source)
		}
		if e.State != evidence.StateAvailable && (len(r.Rows) > 0 || r.Truncated) {
			return nil, fmt.Errorf("evidence %s is %s but has table rows", r.ID, e.State)
		}
		switch e.State {
		case evidence.StateAvailable:
			if r.ObservedAt == nil {
				return nil, fmt.Errorf("evidence %s is available but has no observation time", r.ID)
			}
			e.ObservedAt = r.ObservedAt.Time
			switch {
			case len(r.Rows) > 0 && r.Value != "":
				return nil, fmt.Errorf("evidence %s has both a value and rows", r.ID)
			case len(r.Rows) > 0:
				rows, err := rowsOf(r)
				if err != nil {
					return nil, err
				}
				e.Rows, e.Truncated = rows, r.Truncated
			case r.Truncated:
				return nil, fmt.Errorf("evidence %s is marked truncated but has no rows", r.ID)
			default:
				v, err := finite(r.Value)
				if err != nil {
					return nil, fmt.Errorf("evidence %s has value %q, which is not a finite number", r.ID, r.Value)
				}
				e.Value = v
			}
		case evidence.StateMissing:
		case evidence.StateError:
			if !evidence.IsClass(r.ErrorClass) {
				return nil, fmt.Errorf("evidence %s has unknown error class %q", r.ID, r.ErrorClass)
			}
			e.ErrorClass = r.ErrorClass
		default:
			return nil, fmt.Errorf("evidence %s has unknown state %q", r.ID, r.State)
		}
		out = append(out, e)
	}
	return out, nil
}

// checkDecision refuses a record whose decision the playbook, evaluated on
// the recorded evidence, would not have produced. The result is only compared;
// what is rendered is the stored decision.
func checkDecision(pb *playbook.Playbook, ev []evidence.Evidence, stored *v1alpha1.DecisionRecord) error {
	want := decisionRecord(playbook.Evaluate(pb, ev))
	if want.Kind != stored.Kind || want.ActionID != stored.ActionID || want.QueryID != stored.QueryID ||
		want.FailedCondition != stored.FailedCondition || want.Hypothesis != stored.Hypothesis ||
		!slices.Equal(want.Missing, stored.Missing) {
		return fmt.Errorf("stored decision (%s %s%s) does not follow from the stored evidence (playbook %s gives %s %s%s)",
			stored.Kind, stored.ActionID, stored.QueryID, pb.ID, want.Kind, want.ActionID, want.QueryID)
	}
	return nil
}
