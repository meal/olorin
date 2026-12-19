package investigate

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"unicode"
	"unicode/utf8"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
	"github.com/meal/olorin/internal/triage"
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
//
// What triage stored (records, findings, log excerpts) is added to the brief
// of any investigation with a target; it changes nothing of the decision,
// the impact or the next step. A stored triage that fails its checks is an
// error, like a stored decision that does: nothing of the record is shown.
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
	if inv.Outcome != v1alpha1.OutcomeNoTarget {
		if b, err = withTriage(b, inv); err != nil {
			return brief.Brief{}, err
		}
		b = withAdvice(b, inv, cat)
	}
	if run := RunOf(inv); run > 1 {
		b.Run = run
	}
	b.ExecutionNote = LiveExecutionNote
	b.TimelineState = tlState
	return b, nil
}

// withTriage adds the stored triage to a brief: the records, the findings
// with their fixed sentences and the log excerpts. The records keep out of
// Evidence, Facts and MissingEvidence, which are the playbook's. The stored
// triage is checked like the stored decision (checkedTriage).
func withTriage(b brief.Brief, inv *v1alpha1.Investigation) (brief.Brief, error) {
	if inv.Triage == nil {
		return b, nil
	}
	records, findings, err := checkedTriage(inv)
	if err != nil {
		return brief.Brief{}, err
	}
	if b.Logs, err = logExcerptsOf(inv); err != nil {
		return brief.Brief{}, err
	}
	b.Findings = findings
	b.Triage = records
	return b, nil
}

// checkedTriage reads the stored triage records and findings back, for the
// brief and for the model alike (AgentBasis). A record must be of a built-in
// query and carry the ID of that query's position; the stored findings must
// be the ones the fixed rules give for the stored records, so a finding is
// never shown, to a person or to the model, that its records do not bear out.
func checkedTriage(inv *v1alpha1.Investigation) ([]evidence.Evidence, []brief.Finding, error) {
	if inv.Triage == nil {
		return nil, nil, nil
	}
	records, err := TriageOf(inv)
	if err != nil {
		return nil, nil, err
	}
	ids := map[string]string{} // query ID -> the ID of its record
	for i, q := range triage.Queries() {
		ids[q.ID] = triage.ID(i)
	}
	seen := map[string]bool{}
	for _, e := range records {
		want, ok := ids[e.QueryID]
		switch {
		case !ok:
			return nil, nil, fmt.Errorf("stored triage record %s is of %q, which is not a built-in query", e.ID, e.QueryID)
		case e.ID != want:
			return nil, nil, fmt.Errorf("stored triage record of %s has the ID %q, its ID is %s", e.QueryID, e.ID, want)
		case seen[e.ID]:
			return nil, nil, fmt.Errorf("stored triage holds the record %s twice", e.ID)
		}
		seen[e.ID] = true
	}

	if n := len(inv.Triage.Findings); n > v1alpha1.MaxFindings {
		return nil, nil, fmt.Errorf("stored triage has %d findings, at most %d are stored", n, v1alpha1.MaxFindings)
	}
	follow := triage.Findings(records)
	var findings []brief.Finding
	for i, f := range inv.Triage.Findings {
		text := triage.Sentence(f.Kind)
		if text == "" {
			return nil, nil, fmt.Errorf("stored triage has unknown finding %q", f.Kind)
		}
		if i >= len(follow) || follow[i].Kind != f.Kind || !slices.Equal(follow[i].Evidence, f.Evidence) {
			return nil, nil, fmt.Errorf("stored finding %s %v does not follow from the stored triage records", f.Kind, f.Evidence)
		}
		findings = append(findings, brief.Finding{Kind: string(f.Kind), Text: text, EvidenceRefs: slices.Clone(f.Evidence)})
	}
	if len(follow) != len(inv.Triage.Findings) {
		return nil, nil, fmt.Errorf("stored triage has %d findings, the stored triage records give %d", len(inv.Triage.Findings), len(follow))
	}
	return records, findings, nil
}

// logExcerptsOf converts the stored log excerpts for a brief. Pod and
// container names and the samples are cleaned like event text: a control or
// bidi character becomes a space. An excerpt that holds no text says why in
// the brief's fixed wording; the source's error text is never stored.
func logExcerptsOf(inv *v1alpha1.Investigation) ([]brief.LogExcerpt, error) {
	stored := LogsOf(inv)
	if n := len(stored); n > v1alpha1.MaxLogExcerpts {
		return nil, fmt.Errorf("stored triage has %d log excerpts, at most %d are stored", n, v1alpha1.MaxLogExcerpts)
	}
	out := make([]brief.LogExcerpt, 0, len(stored))
	for i, l := range stored {
		if want := "L" + strconv.Itoa(i+1); l.ID != want {
			return nil, fmt.Errorf("stored log excerpt %d has the ID %q, its ID is %s", i+1, l.ID, want)
		}
		ex := brief.LogExcerpt{ID: l.ID, Pod: kube.Printable(l.Pod), Container: kube.Printable(l.Container), Previous: l.Previous}
		if l.State != evidence.StateAvailable && (len(l.Patterns) > 0 || l.Lines != 0 || l.Truncated) {
			return nil, fmt.Errorf("stored log excerpt %s is %s but holds lines", l.ID, l.State)
		}
		if l.State != evidence.StateError && l.ErrorClass != "" {
			return nil, fmt.Errorf("stored log excerpt %s is %s but has an error class", l.ID, l.State)
		}
		switch l.State {
		case evidence.StateAvailable:
			ex.Lines, ex.Truncated = l.Lines, l.Truncated
			for _, p := range l.Patterns {
				ex.Patterns = append(ex.Patterns, brief.LogPattern{Count: p.Count, Sample: kube.Printable(p.Sample)})
			}
		case evidence.StateMissing:
			ex.Unavailable = brief.LogMissing
		case evidence.StateError:
			if !evidence.IsClass(l.ErrorClass) {
				return nil, fmt.Errorf("stored log excerpt %s has unknown error class %q", l.ID, l.ErrorClass)
			}
			reason := brief.LogUnreadable
			if l.Pod == "" && l.Container == "" {
				reason = brief.LogContainersUnknown
			}
			ex.Unavailable = brief.LogUnavailable(reason, l.ErrorClass)
		default:
			return nil, fmt.Errorf("stored log excerpt %s has unknown state %q", l.ID, l.State)
		}
		out = append(out, ex)
	}
	return out, nil
}

// maxModelName is the longest model name a stored assessment may carry.
const maxModelName = 128

// withAdvice adds the stored assessment and the records read for it to a
// brief built without them. They are added after the decision, the impact
// and the next step were settled, so they cannot change those. A stored
// assessment that fails its checks is withheld together with its reads; the
// rest of the brief stands.
func withAdvice(b brief.Brief, inv *v1alpha1.Investigation, cat *evidence.Catalog) brief.Brief {
	adv := inv.Advice
	if adv == nil {
		return b
	}
	withheld := b
	withheld.Assessment = &brief.Assessment{Withheld: true}
	reads, a, err := assessmentOf(inv, adv, cat)
	if err != nil {
		return withheld
	}
	advised := b
	advised.Assessment = a
	advised.Evidence = append(slices.Clone(b.Evidence), reads...)
	advised.Facts = slices.Clone(b.Facts)
	advised.MissingEvidence = slices.Clone(b.MissingEvidence)
	for _, e := range reads {
		if e.State == evidence.StateAvailable {
			advised.Facts = append(advised.Facts, brief.Fact{Label: brief.Describe(cat, e.QueryID), EvidenceRefs: []string{e.ID}})
		} else {
			advised.MissingEvidence = append(advised.MissingEvidence, e.ID)
		}
	}
	// Whatever else is wrong with the stored text, the brief the renderer
	// would refuse is not shown: the assessment goes, the rest stays.
	if err := brief.Validate(advised); err != nil {
		return withheld
	}
	return advised
}

// assessmentOf re-checks a stored assessment against the records it cites:
// its state, its counts, its reads, the model name and every hypothesis
// (advisor.CheckHypotheses, which the controller applied before storing).
// It returns the reads as evidence and the assessment to show.
//
// An agent's assessment (mode agent) has the agent's limits and is checked
// with advisor.CheckConclusion: it may hold v1alpha1.MaxAgentReads reads,
// cite the available triage records and log excerpts too, and rule
// explanations out; each hypothesis carries a confidence. Whether the model
// was shown the logs is not stored, so an excerpt that holds text may be
// cited. A two-step assessment keeps its limits and has none of this.
func assessmentOf(inv *v1alpha1.Investigation, adv *v1alpha1.Advice, cat *evidence.Catalog) ([]evidence.Evidence, *brief.Assessment, error) {
	if n := utf8.RuneCountInString(adv.Model); n > maxModelName || !utf8.ValidString(adv.Model) ||
		slices.ContainsFunc([]rune(adv.Model), func(r rune) bool { return !unicode.IsPrint(r) }) {
		return nil, nil, errors.New("stored assessment has a model name that is not printable text of at most 128 characters")
	}
	var agent bool
	switch adv.Mode {
	case "":
	case v1alpha1.AdviceModeAgent:
		agent = true
	default:
		return nil, nil, fmt.Errorf("stored assessment has unknown mode %q", adv.Mode)
	}
	maxReads := v1alpha1.MaxAdviceReads
	if agent {
		maxReads = v1alpha1.MaxAgentReads
	}
	if !agent && adv.Rounds != 0 || adv.Rounds < 0 || adv.Rounds > v1alpha1.MaxAgentRounds {
		return nil, nil, fmt.Errorf("stored assessment has %d rounds", adv.Rounds)
	}
	complete := false
	a := &brief.Assessment{Agent: agent, Rounds: int(adv.Rounds)}
	switch adv.State {
	case v1alpha1.AdviceComplete:
		complete = true
		if adv.Model == "" {
			return nil, nil, errors.New("stored assessment has no model name")
		}
		a.Model = adv.Model
	case v1alpha1.AdviceRejected:
		a.Unavailable = brief.AssessmentRejected
	case v1alpha1.AdviceNoEvidence:
		a.Unavailable = brief.AssessmentNoEvidence
	case v1alpha1.AdviceFailed:
		switch adv.ErrorClass {
		case evidence.ClassUnreachable, evidence.ClassTimeout, evidence.ClassBadResponse, evidence.ClassForbidden:
		default:
			return nil, nil, fmt.Errorf("stored assessment failed with unknown error class %q", adv.ErrorClass)
		}
		a.Unavailable = adv.ErrorClass
	default:
		return nil, nil, fmt.Errorf("stored assessment has unknown state %q", adv.State)
	}
	if n := len(adv.Hypotheses); complete && (n < 1 || n > v1alpha1.MaxAdviceHypotheses) || !complete && n != 0 {
		return nil, nil, fmt.Errorf("stored %s assessment has %d hypotheses", adv.State, n)
	}
	// Only an agent's complete assessment rules anything out.
	maxRuledOut := 0
	if agent && complete {
		maxRuledOut = advisor.MaxRuledOut
	}
	if n := len(adv.RuledOut); n > maxRuledOut {
		return nil, nil, fmt.Errorf("stored %s assessment rules out %d explanations, at most %d are stored", adv.State, n, maxRuledOut)
	}
	if len(adv.Reads) > maxReads {
		return nil, nil, fmt.Errorf("stored assessment has %d reads, at most %d are stored", len(adv.Reads), maxReads)
	}

	own, err := evidenceOf(inv)
	if err != nil {
		return nil, nil, err
	}
	tri, err := TriageOf(inv)
	if err != nil {
		return nil, nil, err
	}
	taken := make(map[string]bool, len(own)+len(tri)+len(adv.Reads))
	for _, e := range slices.Concat(own, tri) {
		taken[e.ID] = true
	}
	for _, r := range adv.Reads {
		if taken[r.ID] {
			return nil, nil, fmt.Errorf("stored read %s repeats the ID of another record", r.ID)
		}
		taken[r.ID] = true
		if _, ok := cat.Query(r.QueryID); !ok {
			return nil, nil, fmt.Errorf("stored read %s is of %q, which is not in the catalogue", r.ID, r.QueryID)
		}
		if r.RequestedBy != v1alpha1.RequestedByPlaybook && r.RequestedBy != v1alpha1.RequestedByModel {
			return nil, nil, fmt.Errorf("stored read %s was requested by %q", r.ID, r.RequestedBy)
		}
	}
	reads, err := recordsOf(inv, adv.Reads, true)
	if err != nil {
		return nil, nil, err
	}

	if agent {
		return agentAssessmentOf(inv, adv, a, slices.Concat(own, tri, reads), reads)
	}
	got := make([]advisor.Hypothesis, 0, len(adv.Hypotheses))
	for _, h := range adv.Hypotheses {
		if h.Confidence != "" {
			return nil, nil, errors.New("stored assessment states a confidence but is not an agent's")
		}
		got = append(got, advisor.Hypothesis{Text: h.Text, Evidence: h.Evidence})
	}
	kept, dropped := advisor.CheckHypotheses(got, append(slices.Clone(own), reads...))
	if dropped > 0 {
		return nil, nil, fmt.Errorf("stored assessment has %d hypotheses that fail the checks", dropped)
	}
	for _, h := range kept {
		a.Hypotheses = append(a.Hypotheses, brief.Hypothesis{Text: h.Text, EvidenceRefs: h.Evidence})
	}
	return reads, a, nil
}

// modelLogs are the stored log excerpts that hold text, as a model is shown
// them.
func modelLogs(inv *v1alpha1.Investigation) []advisor.LogExcerpt {
	var out []advisor.LogExcerpt
	for _, l := range LogsOf(inv) {
		if l.State != evidence.StateAvailable {
			continue
		}
		ex := advisor.LogExcerpt{ID: l.ID, Pod: l.Pod, Container: l.Container, Previous: l.Previous, Lines: l.Lines}
		for _, p := range l.Patterns {
			ex.Patterns = append(ex.Patterns, advisor.LogPattern{Count: p.Count, Sample: p.Sample})
		}
		out = append(out, ex)
	}
	return out
}

// agentAssessmentOf checks the hypotheses and the ruled-out explanations of
// a stored agent's assessment against records, every record the agent could
// have seen, and fills them into a.
//
// The check includes the one that keeps log text out of the assessment
// (advisor.EchoWords): an explanation that repeats a line of a stored excerpt
// fails here too, so the assessment is withheld and the line goes neither
// into the brief's assessment nor into the Slack message built from it,
// whoever wrote it into the record.
func agentAssessmentOf(inv *v1alpha1.Investigation, adv *v1alpha1.Advice, a *brief.Assessment,
	records, reads []evidence.Evidence) ([]evidence.Evidence, *brief.Assessment, error) {
	shown := modelLogs(inv)
	rated := make([]advisor.Rated, 0, len(adv.Hypotheses))
	for _, h := range adv.Hypotheses {
		rated = append(rated, advisor.Rated{Hypothesis: advisor.Hypothesis{Text: h.Text, Evidence: h.Evidence}, Confidence: h.Confidence})
	}
	ruledOut := make([]advisor.Hypothesis, 0, len(adv.RuledOut))
	for _, h := range adv.RuledOut {
		if h.Confidence != "" {
			return nil, nil, errors.New("stored assessment states a confidence in an explanation it rules out")
		}
		ruledOut = append(ruledOut, advisor.Hypothesis{Text: h.Text, Evidence: h.Evidence})
	}
	c := advisor.CheckConclusion(rated, ruledOut, records, shown, nil)
	if c.Dropped > 0 {
		return nil, nil, fmt.Errorf("stored assessment has %d explanations that fail the checks", c.Dropped)
	}
	for _, h := range c.Hypotheses {
		a.Hypotheses = append(a.Hypotheses, brief.Hypothesis{Text: h.Text, EvidenceRefs: h.Evidence, Confidence: h.Confidence})
	}
	for _, h := range c.RuledOut {
		a.RuledOut = append(a.RuledOut, brief.Hypothesis{Text: h.Text, EvidenceRefs: h.Evidence})
	}
	return reads, a, nil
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
	return recordsOf(inv, inv.Evidence, false)
}

// recordsOf converts stored records read in the investigation's window.
// The records of an assessment (advice) also carry who asked for them.
func recordsOf(inv *v1alpha1.Investigation, records []v1alpha1.EvidenceRecord, advice bool) ([]evidence.Evidence, error) {
	if len(records) > 0 && inv.Window == nil {
		return nil, errors.New("stored investigation has evidence but no window")
	}
	out := make([]evidence.Evidence, 0, len(records))
	for _, r := range records {
		e := evidence.Evidence{
			ID: r.ID, Source: r.Source, QueryID: r.QueryID, Unit: r.Unit, State: evidence.State(r.State),
			Start: inv.Window.Start.Time, End: inv.Window.End.Time,
		}
		if advice {
			e.RequestedBy = r.RequestedBy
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
