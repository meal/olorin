package investigate

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

// ErrNoInvestigation means the Incident has no stored investigation yet.
var ErrNoInvestigation = errors.New("incident has no investigation yet")

// LiveExecutionNote words the line saying a proposed change is not executed.
const LiveExecutionNote = "Olorin does not execute it"

// errorClasses are the only error texts a stored record may carry.
var errorClasses = map[string]bool{
	evidence.ClassUnreachable: true, evidence.ClassTimeout: true, evidence.ClassBadQuery: true,
	evidence.ClassMultipleSeries: true, evidence.ClassBadResponse: true, evidence.ClassNotANumber: true,
	evidence.ClassSourceDisabled: true, evidence.ClassForbidden: true,
}

// Brief rebuilds the brief from the stored record. The stored decision is
// used as recorded and never evaluated again. When the playbook or the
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
	cat := k.Catalog

	var b brief.Brief
	switch inv.Outcome {
	case v1alpha1.OutcomeNoTarget:
		b = brief.Build(alert, tl, nil, playbook.Decision{}, nil, cat)
		b.Notice = fmt.Sprintf("service %s is not in the operator configuration; nothing was measured", inc.Spec.Service)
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
	return b, nil
}

func alertOf(inc *v1alpha1.Incident, inv *v1alpha1.Investigation) brief.Alert {
	a := brief.Alert{
		Alertname: inc.Spec.AlertName, Service: inc.Spec.Service, Environment: inc.Spec.Environment,
		Fingerprint: inc.Spec.Fingerprint, Status: string(inc.Spec.State),
		StartsAt: inc.Spec.StartsAt.Time, ReceivedAt: inv.CompletedAt.Time,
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
		switch e.State {
		case evidence.StateAvailable:
			v, err := strconv.ParseFloat(r.Value, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("evidence %s has value %q, which is not a finite number", r.ID, r.Value)
			}
			e.Value = v
			if r.ObservedAt != nil {
				e.ObservedAt = r.ObservedAt.Time
			}
		case evidence.StateMissing:
		case evidence.StateError:
			if !errorClasses[r.ErrorClass] {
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
