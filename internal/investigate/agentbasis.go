package investigate

import (
	"fmt"
	"regexp"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/triage"
)

// AgentBasis is the model's view of inc's stored investigation: the alert,
// the decision line, the playbook's hypothesis, every stored record (the
// investigation's E…, the triage T…, then the reads of a stored assessment),
// the triage findings and, only with showLogs, the available log excerpts.
// Unread, MaxReads, Round and MaxRounds are left for the caller. The advice
// controller starts an agent's assessment from it and `olorin ask` puts a
// question over it. Describe also knows the built-in triage queries.
//
// The stored record is trusted no more here than where it is printed, since
// what it holds is told to the model as the operator's own text:
//
//   - an investigation read with another catalogue than the loaded one is
//     refused: the descriptions would be today's, of values measured under
//     yesterday's;
//   - the triage passes the checks of the brief (checkedTriage,
//     logExcerptsOf): a record is of a built-in query and carries its ID, and
//     the findings are those the stored records give;
//   - an E… record has an ID of that form, and no two records share an ID;
//   - the reads of a stored assessment that fails the brief's checks are left
//     out, as the brief leaves them out.
//
// Without showLogs the excerpts are in LogsNotShown, from which no request is
// built: the model's text is still checked against them, because the brief
// checks a stored assessment against every stored excerpt.
func AgentBasis(inc *v1alpha1.Incident, k *Knowledge, showLogs bool) (advisor.AgentInput, error) {
	inv := inc.Status.Investigation
	if inv == nil {
		return advisor.AgentInput{}, ErrNoInvestigation
	}
	cat := k.Catalog
	if inv.CatalogRevision != cat.Revision() {
		return advisor.AgentInput{}, fmt.Errorf("the investigation was read with catalogue %s, the loaded one is %s",
			kube.Printable(inv.CatalogRevision), cat.Revision())
	}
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
	tri, findings, err := checkedTriage(inv)
	if err != nil {
		return advisor.AgentInput{}, err
	}
	if _, err := logExcerptsOf(inv); err != nil {
		return advisor.AgentInput{}, err
	}
	in.Evidence = append(stored, tri...)
	if adv := inv.Advice; adv != nil {
		// assessmentOf also checks that a read repeats no ID and is of a
		// catalogue query.
		if reads, _, err := assessmentOf(inv, adv, cat); err == nil {
			in.Evidence = append(in.Evidence, reads...)
		}
	}
	seen := make(map[string]bool, len(in.Evidence))
	for i, e := range in.Evidence {
		own := i < len(stored) || i >= len(stored)+len(tri)
		if own && !recordID.MatchString(e.ID) {
			return advisor.AgentInput{}, fmt.Errorf("the stored record %d has the ID %q, want E and a number", i+1, kube.Printable(e.ID))
		}
		if seen[e.ID] {
			return advisor.AgentInput{}, fmt.Errorf("the stored investigation holds the record %s twice", e.ID)
		}
		seen[e.ID] = true
	}
	for _, f := range findings {
		in.Findings = append(in.Findings, advisor.Finding{Text: f.Text, Evidence: f.EvidenceRefs})
	}
	if showLogs {
		in.Logs = modelLogs(inv)
	} else {
		in.LogsNotShown = modelLogs(inv)
	}
	return in, nil
}

// recordID is the ID of a record of the investigation or of its assessment.
var recordID = regexp.MustCompile(`^E[1-9][0-9]{0,3}$`)
