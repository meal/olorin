package investigate

import (
	"context"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
)

// maxRoundReads is how many reads the agent may choose in one round, while
// it has that many left.
const maxRoundReads = 3

// assessInRounds is the agent's assessment. It makes the playbook's read,
// then asks the model up to agent.MaxRounds times which catalogue entries to
// read next, making at most agent.MaxReads reads in all, and then asks for
// the explanation. The model is shown b.agent, the stored investigation with
// its triage records, findings and (when configured) log excerpts, and every
// read made so far. It always returns a result with a state.
//
// The model only ever chooses among the catalogue IDs it is offered; the
// target and window of the reads are those of the two-step assessment.
func (r *AdviceReconciler) assessInRounds(ctx context.Context, inc *v1alpha1.Incident, b basis, agent *config.Agent) *v1alpha1.Advice {
	log := ctrl.LoggerFrom(ctx)
	cat := r.Knowledge.Catalog

	adv := &v1alpha1.Advice{
		Model: r.Advisor.Model, PromptRevision: advisor.AgentPromptRevision(), Mode: v1alpha1.AdviceModeAgent,
		StartedAt: metav1.NewTime(r.Now()),
	}
	finish := func(state v1alpha1.AdviceState, class string) *v1alpha1.Advice {
		adv.State, adv.ErrorClass, adv.CompletedAt = state, class, metav1.NewTime(r.Now())
		return adv
	}
	in := *b.agent
	all := slices.Clone(in.Evidence)
	read := map[string]bool{}
	for _, e := range all {
		read[e.QueryID] = true
	}
	down := map[string]string{} // source → class of the failure that took it out of this assessment
	collectOne := func(ctx context.Context, q evidence.Query, by string) {
		ev := collect(ctx, r.Sources, r.queryTimeout, q, b.target, b.window, down)
		ev.ID = advisor.NextID(all) // E…, after the investigation's own; T… and L… are not counted
		all = append(all, ev)
		read[q.ID] = true
		rec := record(ev)
		rec.RequestedBy = by
		adv.Reads = append(adv.Reads, rec)
	}

	// The read the decision points at, whatever the model does.
	if d := inc.Status.Investigation.Decision; d != nil && d.Kind == "query" {
		if q, ok := cat.Query(d.QueryID); ok && !read[q.ID] {
			collectOne(ctx, q, v1alpha1.RequestedByPlaybook)
		}
	}

	budget, cancel := context.WithTimeout(ctx, r.Budget)
	defer cancel()
	// call runs one model call with what is left of the budget, at most a
	// third of it, and counts it under its step.
	call := func(step string, ask func(context.Context) *advisor.Error) *advisor.Error {
		stepCtx, cancelStep := context.WithTimeout(budget, r.Budget/3)
		defer cancelStep()
		began := time.Now()
		err := ask(stepCtx)
		r.Metrics.modelCalled(step, time.Since(began))
		if err != nil {
			log.Info("model call failed", "step", step, "class", err.Class, "detail", err.Detail)
		}
		return err
	}

	// The configuration is checked when it is loaded; the limits are applied
	// again here because the stored record cannot hold more.
	in.MaxRounds = min(agent.MaxRounds, config.MaxAgentRounds)
	left := min(agent.MaxReads, config.MaxAgentReads)
	for round := 1; round <= in.MaxRounds && left > 0; round++ {
		in.Unread = unread(cat, read)
		if len(in.Unread) == 0 {
			break
		}
		in.Evidence, in.Round, in.MaxReads = all, round, min(maxRoundReads, left)
		var ids []string
		var done bool
		adv.Rounds++
		err := call(advisor.StepPlan, func(ctx context.Context) (err *advisor.Error) {
			ids, done, err = r.model.Plan(ctx, in)
			return err
		})
		if err != nil {
			return finish(v1alpha1.AdviceFailed, err.Class)
		}
		for _, id := range ids {
			if q, ok := cat.Query(id); ok { // Plan accepted only offered IDs, at most in.MaxReads
				collectOne(budget, q, v1alpha1.RequestedByModel)
				left--
			}
		}
		if done {
			break
		}
	}

	// Conclude asks nothing when no record is available; that is not an
	// answer without hypotheses, so it is told apart here.
	if !slices.ContainsFunc(all, func(e evidence.Evidence) bool { return e.State == evidence.StateAvailable }) {
		return finish(v1alpha1.AdviceNoEvidence, "")
	}
	in.Evidence, in.Unread, in.Round, in.MaxReads = all, nil, 0, 0
	var out advisor.Conclusion
	err := call(advisor.StepConclude, func(ctx context.Context) (err *advisor.Error) {
		out, err = r.model.Conclude(ctx, in)
		return err
	})
	if err != nil {
		return finish(v1alpha1.AdviceFailed, err.Class)
	}
	adv.Dropped = int32(out.Dropped)
	if len(out.Hypotheses) == 0 {
		// Without a hypothesis nothing of the answer is shown, so what it
		// rules out is not stored either.
		return finish(v1alpha1.AdviceRejected, "")
	}
	for _, h := range out.Hypotheses {
		adv.Hypotheses = append(adv.Hypotheses, v1alpha1.AdviceHypothesis{Text: h.Text, Evidence: h.Evidence, Confidence: h.Confidence})
	}
	for _, h := range out.RuledOut {
		adv.RuledOut = append(adv.RuledOut, v1alpha1.AdviceHypothesis{Text: h.Text, Evidence: h.Evidence})
	}
	return finish(v1alpha1.AdviceComplete, "")
}

// unread lists the catalogue entries not read yet, in catalogue order, at
// most maxUnread: what one round offers the model.
func unread(cat *evidence.Catalog, read map[string]bool) []evidence.Query {
	var out []evidence.Query
	for _, q := range cat.Queries() {
		if !read[q.ID] && len(out) < maxUnread {
			out = append(out, q)
		}
	}
	return out
}
