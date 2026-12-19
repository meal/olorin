// Package report renders a stored incident as a Markdown document: what
// happened, what was measured, what was decided and what is not known. It is
// a starting point for a post-incident review, written without a model.
package report

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
	"github.com/meal/olorin/internal/triage"
)

// stamp is how the report prints a time, always in UTC.
const stamp = "2006-01-02T15:04:05Z"

// none stands where a value is empty, so that no table cell or list item is
// left blank.
const none = "–"

// Markdown renders the report of inc. b is the incident's validated brief
// (see investigate.Brief), or nil when the incident has no investigation:
// the report then holds only what the Incident itself says. Text that came
// from outside (alert name, service, labels, event text, log samples, model
// text) is escaped so that it cannot form Markdown or HTML.
//
// A brief whose references do not resolve is refused with an error: the
// report prints measured values next to the IDs that carry them and must not
// print a zero for a record it cannot find.
func Markdown(inc *v1alpha1.Incident, b *brief.Brief) (string, error) {
	if inc == nil {
		return "", errors.New("report: no incident")
	}
	if b != nil {
		if err := check(b); err != nil {
			return "", fmt.Errorf("report rejected: %w", err)
		}
	}

	var w strings.Builder
	fmt.Fprintf(&w, "# Incident report: %s · %s · %s\n",
		orNone(esc(inc.Spec.AlertName)), orNone(esc(inc.Spec.Service)), orNone(esc(inc.Spec.Environment)))
	if b != nil && esc(b.Notice) != "" {
		fmt.Fprintf(&w, "\n%s\n", esc("Notice: "+b.Notice))
	}
	section := func(name string, blocks ...string) {
		fmt.Fprintf(&w, "\n## %s\n\n%s\n", name, strings.Join(blocks, "\n\n"))
	}

	section("Summary", summary(inc, b))
	if b == nil {
		section("Investigation", "No investigation is stored for this incident, so this report holds only what the alert itself said.")
	} else {
		section("Impact", orDefault(esc(brief.ImpactText(*b)), "Not stated."))
		section("Workload findings", findings(b))
		section("Measurements", measurements(b)...)
		section("Decision and next step", decision(b))
		section("Hypotheses", hypotheses(b)...)
		section("Ruled out", ruledOut(b)...)
		section("Missing evidence", missing(b))
		section("Timeline (recorded event text, not verified against evidence)", timeline(b)...)
		section("Log excerpts (untrusted output of the workload, not verified)", logs(b)...)
	}
	section("Delivery", delivery(inc.Status.Delivery))
	section("Root cause", "To be written by the people who handled the incident. Olorin does not state a root cause.")
	section("Follow-ups", "To be written by the people who handled the incident.")
	return w.String(), nil
}

// check refuses a brief the report cannot print truthfully: a reference to a
// record that is not there, an impact whose values were not measured, a step
// without what its wording needs. It is not brief.Validate: it checks only
// what this renderer relies on, and it knows the triage records and the log
// excerpts.
func check(b *brief.Brief) error {
	ev, triage, logIDs := map[string]evidence.Evidence{}, map[string]evidence.Evidence{}, map[string]bool{}
	for _, e := range b.Evidence {
		ev[e.ID] = e
	}
	for _, e := range b.Triage {
		triage[e.ID] = e
	}
	for _, l := range b.Logs {
		logIDs[l.ID] = true
	}
	measured := func(id string) (evidence.Evidence, bool) {
		if e, ok := triage[id]; ok {
			return e, true
		}
		e, ok := ev[id]
		return e, ok
	}

	if n := len(b.Impact.EvidenceRefs); n != 0 && n != 2 {
		return fmt.Errorf("impact must reference baseline and symptom evidence, or none; got %d", n)
	}
	for _, id := range b.Impact.EvidenceRefs {
		e, ok := ev[id]
		switch {
		case !ok:
			return fmt.Errorf("impact references %s, which is not a record of the investigation", id)
		case e.State != evidence.StateAvailable:
			return fmt.Errorf("impact rests on evidence %s, which is %s", id, e.State)
		case len(e.Rows) > 0:
			return fmt.Errorf("impact references %s, a table", id)
		}
	}
	for _, f := range b.Findings {
		for _, id := range f.EvidenceRefs {
			if _, ok := triage[id]; !ok {
				return fmt.Errorf("finding %s references %s, which is not a triage record", f.Kind, id)
			}
		}
	}
	for _, h := range b.Hypotheses {
		for _, id := range h.EvidenceRefs {
			if _, ok := measured(id); !ok {
				return fmt.Errorf("hypothesis references unknown evidence %s", id)
			}
		}
	}
	if a := b.Assessment; shown(a) {
		for _, h := range slices.Concat(a.Hypotheses, a.RuledOut) {
			for _, id := range h.EvidenceRefs {
				if _, ok := measured(id); !ok && !logIDs[id] {
					return fmt.Errorf("assessment references unknown evidence %s", id)
				}
			}
		}
	}
	for _, id := range b.MissingEvidence {
		e, ok := measured(id)
		if !ok {
			return fmt.Errorf("missing-evidence list references unknown evidence %s", id)
		}
		if e.State == evidence.StateAvailable {
			return fmt.Errorf("evidence %s is listed as missing but is available", id)
		}
	}

	switch step := b.NextStep; step.Kind {
	case playbook.StepAction:
		switch {
		case step.Withheld:
		case step.Action == nil || step.Action.ID != step.ID:
			return fmt.Errorf("action step %q has no matching typed action", step.ID)
		}
	case playbook.StepQuery, playbook.StepNone:
	default:
		return fmt.Errorf("unknown next step kind %q", step.Kind)
	}
	switch b.TimelineState {
	case "", brief.TimelineTruncated, brief.TimelineUnavailable:
	default:
		return fmt.Errorf("unknown timeline state %q", b.TimelineState)
	}
	return nil
}

// shown reports whether an assessment holds text the report prints.
func shown(a *brief.Assessment) bool {
	return a != nil && !a.Withheld && a.Unavailable == ""
}

// summary is the table of what the Incident itself says.
func summary(inc *v1alpha1.Incident, b *brief.Brief) string {
	spec := inc.Spec
	resolved := spec.State == v1alpha1.StateResolved
	ended := spec.EndsAt != nil && !spec.EndsAt.IsZero()

	phase := string(inc.Status.Phase)
	if phase == "" { // the controller has not written it yet
		phase = string(v1alpha1.PhaseFiring)
		if resolved {
			phase = string(v1alpha1.PhaseResolved)
		}
	}
	// A firing alert may carry an expected end; it is not a resolution.
	resolvedAt, duration := "not resolved", "not resolved"
	if resolved {
		resolvedAt, duration = "time not recorded", "not known"
		if ended {
			resolvedAt = spec.EndsAt.UTC().Format(stamp)
			if d := spec.EndsAt.Sub(spec.StartsAt.Time); !spec.StartsAt.IsZero() && d >= 0 {
				duration = d.Round(time.Second).String()
			}
		}
	}

	rows := [][]string{
		{"Incident", esc(inc.Name)},
		{"Alert", esc(spec.AlertName)},
		{"Service", esc(spec.Service)},
		{"Environment", esc(spec.Environment)},
		{"Cluster", esc(spec.Cluster)},
		{"Phase", esc(phase)},
		{"Started", when(spec.StartsAt.Time)},
		{"Received", when(spec.FirstReceivedAt.Time)},
		{"Resolved", resolvedAt},
		{"Duration", duration},
	}
	keys := make([]string, 0, len(spec.Labels))
	for k := range spec.Labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		rows = append(rows, []string{esc("Label " + k), esc(string(spec.Labels[k]))})
	}
	if b != nil && b.Run > 1 {
		rows = append(rows, []string{"Investigation run", strconv.Itoa(b.Run)})
	}
	return table([]string{"Field", "Value"}, rows)
}

// findings lists what triage found, each with the records it follows from
// and what they measured.
func findings(b *brief.Brief) string {
	if len(b.Findings) == 0 {
		if len(b.Triage) == 0 {
			return "Triage did not run for this incident."
		}
		return noFindings(b.Triage)
	}
	var lines []string
	for _, f := range b.Findings {
		text := f.Text
		if esc(text) == "" {
			text = f.Kind
		}
		lines = append(lines, item("- ", text+refs(f.EvidenceRefs)))
		for _, id := range f.EvidenceRefs {
			e := byID(b.Triage, id)
			what := stateText(e)
			if e.State == evidence.StateAvailable {
				what = strings.TrimSpace(value(e) + " " + e.Unit)
			}
			lines = append(lines, item("  - ", id+" "+describe(b, e)+": "+what))
		}
	}
	out := strings.Join(lines, "\n")
	// A finding about the alert's history is found without the workload.
	if unread := unreadWorkload(b.Triage); unread != "" {
		out += "\n\n" + esc("This list is not complete: triage could not read the workload. Not available: "+unread+".")
	}
	return out
}

// The triage records (spec, section 2) by what their absence means when
// triage found nothing.
var (
	// replicaRecords are read from the Deployment itself. Without them the
	// workload was not read: the Deployment is read first, and without it
	// every workload read is missing.
	replicaRecords = []string{"T1", "T2"}
	// countRecords always have a value when their read worked, so one that
	// is missing was not read. The other records are missing on a healthy
	// workload too: a table without rows, a rollout without a ReplicaSet, a
	// workload without an autoscaler.
	countRecords = []string{"T3", "T6", "T8", "T12", "T13"}
)

// unreadWorkload names the replica records that have no value, each with its
// state. It is empty when the workload was read.
func unreadWorkload(triage []evidence.Evidence) string {
	var unread []string
	for _, id := range replicaRecords {
		e := byID(triage, id)
		switch {
		case e.ID == "":
			unread = append(unread, id+" (not stored)")
		case e.State == evidence.StateError && e.ErrorClass != "":
			unread = append(unread, id+" ("+string(e.State)+": "+e.ErrorClass+")")
		case e.State != evidence.StateAvailable:
			unread = append(unread, id+" ("+string(e.State)+")")
		}
	}
	return strings.Join(unread, ", ")
}

// noFindings says what it means that triage, which ran, found nothing. That
// is a result only for what was read: a workload that could not be read and
// a read that failed are not a clean bill of health.
func noFindings(triage []evidence.Evidence) string {
	if unread := unreadWorkload(triage); unread != "" {
		return esc("Triage could not read the workload, so that it found nothing says nothing about the workload. Not available: " + unread + ".")
	}
	stored := map[string]bool{}
	for _, e := range triage {
		stored[e.ID] = true
	}

	var failed, empty []string
	for _, e := range triage {
		switch {
		case e.State == evidence.StateError:
			failed = append(failed, e.ID)
		case e.State != evidence.StateAvailable && slices.Contains(countRecords, e.ID):
			empty = append(empty, e.ID)
		}
	}
	for _, id := range countRecords {
		if !stored[id] {
			empty = append(empty, id)
		}
	}
	if len(failed)+len(empty) == 0 {
		return "None: the workload reads show none of the conditions triage looks for."
	}
	text := "None: the workload reads that succeeded show none of the conditions triage looks for."
	if len(failed) > 0 {
		text += " Reads that failed: " + strings.Join(failed, ", ") + "."
	}
	if len(empty) > 0 {
		text += " Reads without a value: " + strings.Join(empty, ", ") + "."
	}
	return esc(text)
}

// records is every record of the brief once: the investigation's and the
// ones read for the assessment, then the triage records. A triage record
// that Evidence holds too (a brief may list the T records in both, so that
// citations resolve) is taken from there.
func records(b *brief.Brief) []evidence.Evidence {
	seen := map[string]bool{}
	for _, e := range b.Evidence {
		seen[e.ID] = true
	}
	all := slices.Clone(b.Evidence)
	for _, e := range b.Triage {
		if !seen[e.ID] {
			all = append(all, e)
		}
	}
	return all
}

// measurements is the table of every record: the investigation's, the ones
// read for the assessment and the triage records. The window is printed once
// when all records share it.
func measurements(b *brief.Brief) []string {
	all := records(b)
	if len(all) == 0 {
		return []string{"Nothing was measured."}
	}
	shared := true
	for _, e := range all[1:] {
		shared = shared && e.Start.Equal(all[0].Start) && e.End.Equal(all[0].End)
	}
	header := []string{"ID", "Record", "Value", "Unit", "State", "Observed"}
	if !shared {
		header = append(header, "Window")
	}
	rows := make([][]string, 0, len(all))
	for _, e := range all {
		name := describe(b, e)
		if name != e.QueryID {
			name += " (" + e.QueryID + ")"
		}
		switch e.RequestedBy {
		case brief.RequestedByPlaybook:
			name += "; read because the playbook asked"
		case brief.RequestedByModel:
			name += "; requested by the model"
		}
		// What a record that is not available holds was not measured.
		val, observed := "", ""
		if e.State == evidence.StateAvailable {
			val, observed = value(e), when(e.ObservedAt)
		}
		row := []string{esc(e.ID), esc(name), esc(val), esc(e.Unit), esc(stateText(e)), observed}
		if !shared {
			row = append(row, window(e))
		}
		rows = append(rows, row)
	}
	out := []string{table(header, rows)}
	if shared {
		out = slices.Insert(out, 0, "Each record covers the window "+window(all[0])+".")
	}
	return out
}

// decision is the procedure, what it decided and the one step it recommends.
func decision(b *brief.Brief) string {
	procedure := "Procedure: no matching procedure."
	if r := b.RunbookRef; r != nil {
		where := r.Revision
		if r.Path != "" {
			where = r.Path + " @ " + r.Revision
		}
		procedure = fmt.Sprintf("Procedure: %s v%d (%s)", r.ID, r.Version, where)
	}
	what := string(playbook.StepNone)
	if b.NextStep.Kind != playbook.StepNone {
		what = string(b.NextStep.Kind) + " " + b.NextStep.ID
	}
	step := brief.NextStepText(*b)
	lines := []string{item("- ", procedure), item("- ", "Decision: "+what), item("- ", "Next step: "+step[0])}
	for _, more := range step[1:] {
		lines = append(lines, item("- ", more))
	}
	return strings.Join(lines, "\n")
}

// hypotheses are the playbook's explanation and, under its own label, the
// model's.
func hypotheses(b *brief.Brief) []string {
	out := []string{"None from a playbook."}
	if len(b.Hypotheses) > 0 {
		out = []string{"From the playbook:", hypothesisList(b.Hypotheses)}
	}
	a := b.Assessment
	if a == nil {
		return out
	}
	out = append(out, esc(brief.AssessmentHeading(a)))
	if !shown(a) {
		return out
	}
	if a.Agent {
		out = append(out, "The model worked as an agent: it chose records to read, saw them and chose again. Rounds of reads: "+strconv.Itoa(a.Rounds)+".")
	}
	if len(a.Hypotheses) == 0 {
		return append(out, "The model gave no explanation that passed the checks.")
	}
	return append(out, hypothesisList(a.Hypotheses))
}

// ruledOut is what an agent says the evidence speaks against.
func ruledOut(b *brief.Brief) []string {
	a := b.Assessment
	if !shown(a) || len(a.RuledOut) == 0 {
		return []string{"None."}
	}
	return []string{
		esc(fmt.Sprintf("The model says the evidence speaks against these explanations (%s; not verified, may be wrong):", a.Model)),
		hypothesisList(a.RuledOut),
	}
}

// hypothesisList is one item per explanation with the records it cites and,
// for an agent's, its confidence. A confidence outside the known values is
// not printed.
func hypothesisList(hs []brief.Hypothesis) string {
	lines := make([]string, len(hs))
	for i, h := range hs {
		text := brief.HypothesisText(h)
		switch h.Confidence {
		case v1alpha1.ConfidenceLow, v1alpha1.ConfidenceMedium, v1alpha1.ConfidenceHigh:
			text += " (confidence: " + h.Confidence + ")"
		}
		lines[i] = item("- ", text)
	}
	return strings.Join(lines, "\n")
}

// missing lists the records the brief names as missing, with their state.
func missing(b *brief.Brief) string {
	if len(b.MissingEvidence) == 0 {
		return "None."
	}
	// The brief's helper looks a record up in Evidence; a triage record may
	// be listed too.
	view := *b
	view.Evidence = records(b)
	lines := make([]string, len(b.MissingEvidence))
	for i, id := range b.MissingEvidence {
		lines[i] = item("- ", brief.MissingText(view, id))
	}
	return strings.Join(lines, "\n")
}

// timeline is the table of recorded events, or why there is none.
func timeline(b *brief.Brief) []string {
	const incomplete = "The timeline may be incomplete: the namespace held more than 2,000 events; the events found are shown."
	if b.TimelineState == brief.TimelineUnavailable {
		return []string{"The Kubernetes event list could not be read, so events are not shown."}
	}
	truncated := b.TimelineState == brief.TimelineTruncated
	if len(b.Timeline) == 0 {
		if truncated {
			return []string{"No events were found.\n" + incomplete}
		}
		return []string{"No events."}
	}
	rows := make([][]string, len(b.Timeline))
	for i, e := range b.Timeline {
		rows[i] = []string{when(e.T), esc(e.Kind), esc(e.Object), esc(e.Message)}
	}
	out := []string{table([]string{"Time", "Type", "Object", "Event"}, rows)}
	if truncated {
		out = slices.Insert(out, 0, incomplete)
	}
	return out
}

// logs prints each excerpt under its own heading. The samples are the
// workload's own output: they go into a fenced block as they are, one line
// per group of similar lines.
func logs(b *brief.Brief) []string {
	if len(b.Logs) == 0 {
		return []string{"None."}
	}
	var out []string
	for _, l := range b.Logs {
		title := fmt.Sprintf("%s: pod %s, container %s", l.ID, l.Pod, l.Container)
		if l.Previous {
			title += " (previous instance)"
		}
		out = append(out, "### "+orNone(esc(title)))
		if l.Unavailable != "" {
			out = append(out, esc("Not available ("+l.Unavailable+")."))
			continue
		}
		read := "Lines read: " + strconv.Itoa(l.Lines)
		if l.Truncated {
			read += "; the tail was cut at the size limit, so fewer lines than asked for were read"
		}
		if len(l.Patterns) == 0 {
			out = append(out, read+". No lines were kept.")
			continue
		}
		out = append(out, read+". Each line below is one group of similar lines: how many there were, then the newest of them.")
		width := 0
		for _, p := range l.Patterns {
			width = max(width, len(strconv.Itoa(p.Count)))
		}
		lines := make([]string, len(l.Patterns))
		for i, p := range l.Patterns {
			lines[i] = fmt.Sprintf("%*d×  %s", width, p.Count, p.Sample)
		}
		out = append(out, fenced(lines))
	}
	return out
}

// delivery says where the incident's Slack message is and how posting went.
func delivery(d *v1alpha1.Delivery) string {
	if d == nil {
		return "No Slack delivery is recorded for this incident."
	}
	state := "no attempt is recorded"
	switch d.State {
	case v1alpha1.DeliveryDelivered:
		state = "delivered"
	case v1alpha1.DeliveryFailed:
		state = "the last attempt failed"
		if esc(d.ErrorClass) != "" {
			state += " (" + d.ErrorClass + ")"
		}
	}
	lines := []string{item("- ", "Slack message: "+state+".")}
	if esc(d.Channel) != "" {
		lines = append(lines, item("- ", "Channel: "+d.Channel))
	}
	if esc(d.TS) != "" {
		lines = append(lines, item("- ", "Message timestamp: "+d.TS))
	}
	if d.DeliveredAt != nil && !d.DeliveredAt.IsZero() {
		lines = append(lines, "- Last delivered: "+when(d.DeliveredAt.Time))
	}
	if d.Attempts > 0 {
		lines = append(lines, "- Failed attempts in a row: "+strconv.Itoa(int(d.Attempts)))
	}
	if d.Closed {
		lines = append(lines, "- The message is closed and is not edited again.")
	}
	return strings.Join(lines, "\n")
}

// byID is the last record of rs with id, as the brief resolves one.
func byID(rs []evidence.Evidence, id string) evidence.Evidence {
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i].ID == id {
			return rs[i]
		}
	}
	return evidence.Evidence{}
}

// describe names a record: the label of the brief's fact about it, which is
// the catalogue's description; for a triage record, of which the brief holds
// no fact, the fixed description of its built-in query, as the brief's
// findings name it; or else its query ID.
func describe(b *brief.Brief, e evidence.Evidence) string {
	name := e.QueryID
	if d, ok := triage.Describe(e.QueryID); ok {
		name = d
	}
	for _, f := range b.Facts {
		if len(f.EvidenceRefs) == 1 && f.EvidenceRefs[0] == e.ID && esc(f.Label) != "" {
			name = f.Label
		}
	}
	return name
}

// value is what an available record measured, without its unit: one number,
// or a table's rows.
func value(e evidence.Evidence) string {
	if len(e.Rows) == 0 {
		return number(e.Value)
	}
	rows := make([]string, len(e.Rows))
	for i, r := range e.Rows {
		rows[i] = r.Label + " " + number(r.Value)
	}
	out := strings.Join(rows, ", ")
	if e.Truncated {
		out += " (more not shown)"
	}
	return out
}

func number(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// stateText is a record's state and, for a failed live read, its error
// class. The source's error text is never shown.
func stateText(e evidence.Evidence) string {
	if e.State == evidence.StateError && e.ErrorClass != "" {
		return string(e.State) + " (" + e.ErrorClass + ")"
	}
	return string(e.State)
}

func refs(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return " [" + strings.Join(ids, ", ") + "]"
}

// when is a time in UTC, or a dash for one that was never set.
func when(t time.Time) string {
	if t.IsZero() {
		return none
	}
	return t.UTC().Format(stamp)
}

func window(e evidence.Evidence) string {
	if e.Start.IsZero() && e.End.IsZero() {
		return none
	}
	return when(e.Start) + " to " + when(e.End)
}

func orNone(s string) string { return orDefault(s, none) }

func orDefault(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// item is a list item of outside text, escaped as one line.
func item(marker, text string) string { return marker + orNone(esc(text)) }

// table lays out a table. The cells are escaped by the caller; an empty one
// is shown as a dash.
func table(header []string, rows [][]string) string {
	var w strings.Builder
	line := func(cells []string) {
		for _, c := range cells {
			w.WriteString("| " + orNone(c) + " ")
		}
		w.WriteString("|")
	}
	line(header)
	w.WriteString("\n|" + strings.Repeat("---|", len(header)))
	for _, r := range rows {
		w.WriteString("\n")
		line(r)
	}
	return w.String()
}
