package playbook

import "github.com/meal/olorin/internal/evidence"

// StepKind is the kind of next step a decision recommends.
type StepKind string

const (
	// StepAction recommends the playbook's action (never executed here).
	StepAction StepKind = "action"
	// StepQuery recommends a read from the query catalogue.
	StepQuery StepKind = "query"
	// StepNone means there is nothing to recommend.
	StepNone StepKind = "none"
)

// Hypothesis texts for outcomes the playbook itself does not word.
const (
	HypothesisInsufficient = "Not enough evidence to choose between hypotheses."
	HypothesisStateChanged = "The current state does not match the state the procedure expects."
)

// Decision is the single next step chosen for an incident.
type Decision struct {
	Kind            StepKind
	ActionID        string
	QueryID         string
	Hypothesis      string
	Missing         []string   // evidence IDs whose state is missing or error
	FailedCondition *Condition // the condition that blocked the action, if any
}

// Evaluate decides the next step and fails closed: the action is recommended
// only when all of the playbook's evidence is available and every condition
// holds. Otherwise the step is the read that fills the gap or tells the
// hypotheses apart.
func Evaluate(pb *Playbook, ev []evidence.Evidence) Decision {
	byQuery := make(map[string]evidence.Evidence, len(ev))
	for _, e := range ev {
		byQuery[e.QueryID] = e
	}

	var d Decision
	firstGap := ""
	for _, id := range pb.Evidence {
		e, ok := byQuery[id]
		if ok && e.State == evidence.StateAvailable {
			continue
		}
		if firstGap == "" {
			firstGap = id
		}
		if ok {
			d.Missing = append(d.Missing, e.ID)
		}
	}
	if firstGap != "" {
		d.Kind, d.QueryID, d.Hypothesis = StepQuery, firstGap, HypothesisInsufficient
		return d
	}

	for i := range pb.Conditions {
		c := &pb.Conditions[i]
		// A condition Load would have rejected never holds.
		if op, ok := ops[c.Op]; ok && c.Threshold != nil && op(byQuery[c.Evidence].Value, *c.Threshold) {
			continue
		}
		d.Kind, d.FailedCondition = StepQuery, c
		d.QueryID, d.Hypothesis = c.Evidence, HypothesisStateChanged
		if c.Otherwise != nil {
			d.QueryID, d.Hypothesis = c.Otherwise.Query, c.Otherwise.Hypothesis
		}
		return d
	}

	d.Kind, d.ActionID, d.Hypothesis = StepAction, pb.Action.ID, pb.Hypothesis
	return d
}
