package investigate

import (
	"fmt"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/triage"
)

// AgentBasis is the model's view of inc's stored investigation: the alert,
// the decision line, the playbook's hypothesis, every stored record (the
// investigation's E…, the triage T…, then the reads of a stored assessment),
// the triage findings and, only with showLogs, the available log excerpts.
// Unread, MaxReads, Round and MaxRounds are left for the caller. The advice
// controller starts an agent's assessment from it and `olorin ask` puts a
// question over it. Describe also knows the built-in triage queries.
func AgentBasis(inc *v1alpha1.Incident, k *Knowledge, showLogs bool) (advisor.AgentInput, error) {
	inv := inc.Status.Investigation
	if inv == nil {
		return advisor.AgentInput{}, ErrNoInvestigation
	}
	cat := k.Catalog
	in := advisor.AgentInput{Input: advisor.Input{
		Alert: advisor.Alert{
			Name: kube.Printable(inc.Spec.AlertName), Service: kube.Printable(inc.Spec.Service),
			Environment: kube.Printable(inc.Spec.Environment),
		},
		Decision: advisor.DecisionLine("", ""),
		Describe: func(id string) string {
			if d, ok := triage.Describe(id); ok {
				return d
			}
			return brief.Describe(cat, id)
		},
	}}
	if d := inv.Decision; d != nil {
		id := d.QueryID
		if d.Kind == "action" {
			id = d.ActionID
		}
		in.Decision = advisor.DecisionLine(d.Kind, id)
		in.Hypothesis = d.Hypothesis
	}
	stored, err := evidenceOf(inv)
	if err != nil {
		return advisor.AgentInput{}, err
	}
	tri, err := TriageOf(inv)
	if err != nil {
		return advisor.AgentInput{}, err
	}
	in.Evidence = append(stored, tri...)
	if adv := inv.Advice; adv != nil {
		reads, err := recordsOf(inv, adv.Reads, true)
		if err != nil {
			return advisor.AgentInput{}, fmt.Errorf("assessment reads: %w", err)
		}
		in.Evidence = append(in.Evidence, reads...)
	}
	if inv.Triage != nil {
		for _, f := range inv.Triage.Findings {
			text := triage.Sentence(f.Kind)
			if text == "" {
				return advisor.AgentInput{}, fmt.Errorf("stored triage has unknown finding %q", f.Kind)
			}
			in.Findings = append(in.Findings, advisor.Finding{Text: text, Evidence: append([]string(nil), f.Evidence...)})
		}
	}
	if showLogs {
		for _, l := range LogsOf(inv) {
			if l.State != evidence.StateAvailable {
				continue
			}
			ex := advisor.LogExcerpt{ID: l.ID, Pod: l.Pod, Container: l.Container, Previous: l.Previous, Lines: l.Lines}
			for _, p := range l.Patterns {
				ex.Patterns = append(ex.Patterns, advisor.LogPattern{Count: p.Count, Sample: p.Sample})
			}
			in.Logs = append(in.Logs, ex)
		}
	}
	return in, nil
}
