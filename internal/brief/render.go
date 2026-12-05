package brief

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

// number matches a standalone numeric token. Digits attached to letters
// ("p95") are part of a name and do not match.
var number = regexp.MustCompile(`\b\d+(\.\d+)?\b`)

// Numbers returns the standalone numbers in text. Validate allows one in
// the impact, a fact label, a hypothesis or the next step's summary only when
// it is the value of evidence the text references; knowledge text, which
// references none, may hold none.
func Numbers(text string) []string { return number.FindAllString(text, -1) }

// gluedNumber matches an ASCII digit run that starts a token and runs straight
// into a letter: "3x", "2nd", "10ms". A letter before the digits ("p95",
// "E9") makes a name and does not match.
var gluedNumber = regexp.MustCompile(`(^|[^A-Za-z0-9_])[0-9]+[A-Za-z]`)

// wordToken matches a run of ASCII label characters; underscoreDigits a
// digit run joined to an underscore within one.
var (
	wordToken        = regexp.MustCompile(`[A-Za-z0-9_]+`)
	underscoreDigits = regexp.MustCompile(`[0-9]_|_[0-9]`)
)

// underscoreNumber reports whether a token of text that does not start with a
// letter joins digits with an underscore: "1_000", "3_workers", "10_". A
// token starting with a letter is a name ("p95_wait", "wait_p95").
func underscoreNumber(text string) bool {
	for _, tok := range wordToken.FindAllString(text, -1) {
		if c := tok[0]; (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && underscoreDigits.MatchString(tok) {
			return true
		}
	}
	return false
}

// FreeOfNumbers reports whether model-written text states no number at all:
// Numbers finds none, no digit is glued to a following letter or, outside a
// name, to an underscore, and no rune outside ASCII is a number (fullwidth or
// Arabic-Indic digits, "½", "Ⅻ"). Row labels the text may name are removed
// before calling it (StripLabels).
func FreeOfNumbers(text string) bool {
	if len(Numbers(text)) > 0 || gluedNumber.MatchString(text) || underscoreNumber(text) {
		return false
	}
	return !strings.ContainsFunc(text, func(r rune) bool { return r > unicode.MaxASCII && unicode.IsNumber(r) })
}

func formatValue(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// StripLabels removes the row labels of the table records in ev from text,
// longest label first, so that digits inside a label ("worker-2") are not read
// as measurements. A label is removed only where it stands as a whole token:
// not preceded by a label character, and not followed by a label character
// other than "."; a "." after it ends the token only when no letter or digit
// follows, so a sentence may end with a label but "5.5" is not the label "5"
// followed by ".5". Each removed label becomes a space. A label without an
// ASCII letter ("5", "10-2") is never removed: it would hide a number.
func StripLabels(text string, ev []evidence.Evidence) string {
	var labels []string
	for _, e := range ev {
		if !isTable(e) {
			continue
		}
		for _, r := range e.Rows {
			if hasLetter(r.Label) {
				labels = append(labels, r.Label)
			}
		}
	}
	sort.SliceStable(labels, func(i, j int) bool { return len(labels[i]) > len(labels[j]) })
	for _, l := range labels {
		text = stripToken(text, l)
	}
	return text
}

func hasLetter(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' })
}

func alnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// stripToken replaces each whole-token occurrence of label in text with a space.
func stripToken(text, label string) string {
	var out strings.Builder
	i := 0
	for {
		j := strings.Index(text[i:], label)
		if j < 0 {
			out.WriteString(text[i:])
			return out.String()
		}
		start, end := i+j, i+j+len(label)
		whole := start == 0 || !evidence.IsLabelChar(rune(text[start-1]))
		if whole && end < len(text) {
			switch c := text[end]; {
			case c == '.':
				whole = end+1 >= len(text) || !alnum(text[end+1])
			case alnum(c) || c == '_' || c == ':' || c == '/' || c == '-':
				whole = false
			}
		}
		out.WriteString(text[i:start])
		if whole {
			out.WriteByte(' ')
		} else {
			out.WriteString(label)
		}
		i = end
	}
}

// Validate checks that the brief says nothing it cannot back: every reference
// resolves, facts rest on available evidence, free text holds no number that
// is not a referenced measurement, and no action or precedent is offered
// without its preconditions.
func Validate(b Brief) error {
	byID := make(map[string]evidence.Evidence, len(b.Evidence))
	for _, e := range b.Evidence {
		byID[e.ID] = e
	}
	checkText := func(what, text string, refs []string, needAvailable bool) error {
		allowed := map[string]bool{}
		var cited []evidence.Evidence
		for _, ref := range refs {
			e, ok := byID[ref]
			if !ok {
				return fmt.Errorf("%s references unknown evidence %s", what, ref)
			}
			if needAvailable && e.State != evidence.StateAvailable {
				return fmt.Errorf("%s rests on evidence %s, which is %s", what, ref, e.State)
			}
			if e.State == evidence.StateAvailable {
				if !isTable(e) {
					allowed[formatValue(e.Value)] = true // a table's own Value is zero and means nothing
				}
				for _, r := range e.Rows {
					allowed[formatValue(r.Value)] = true
				}
				cited = append(cited, e)
			}
		}
		for _, tok := range Numbers(StripLabels(text, cited)) {
			if !allowed[tok] {
				return fmt.Errorf("%s contains the number %s, which is not a referenced measurement: %q", what, tok, text)
			}
		}
		return nil
	}

	for _, s := range b.renderedText() {
		for _, r := range s {
			if unicode.IsControl(r) {
				return fmt.Errorf("text contains a control character and could forge brief lines: %q", s)
			}
		}
	}
	for _, e := range b.Evidence {
		if !isTable(e) {
			continue
		}
		for _, r := range e.Rows {
			if !evidence.ValidLabel(r.Label) {
				return fmt.Errorf("evidence %s has the row label %q, which is empty, longer than %d bytes or has characters outside %s",
					e.ID, r.Label, evidence.MaxLabel, evidence.LabelChars)
			}
		}
	}
	if err := checkText("impact", b.Impact.Label, b.Impact.EvidenceRefs, true); err != nil {
		return err
	}
	for _, ref := range b.Impact.EvidenceRefs {
		if isTable(byID[ref]) {
			return fmt.Errorf("impact references %s, a table", ref)
		}
	}
	if n := len(b.Impact.EvidenceRefs); n != 0 && n != 2 {
		return fmt.Errorf("impact must reference baseline and symptom evidence, or none; got %d", n)
	}
	for _, f := range b.Facts {
		if len(f.EvidenceRefs) == 0 {
			return fmt.Errorf("fact %q has no evidence", f.Label)
		}
		if err := checkText("fact", f.Label, f.EvidenceRefs, true); err != nil {
			return err
		}
	}
	for _, h := range b.Hypotheses {
		if err := checkText("hypothesis", h.Text, h.EvidenceRefs, false); err != nil {
			return err
		}
	}
	if err := validateAssessment(b, byID); err != nil {
		return err
	}
	// Records read for the assessment may fail without touching the
	// decision: only the investigation's own count against an action.
	var ownMissing []string
	for _, id := range b.MissingEvidence {
		e, ok := byID[id]
		if !ok {
			return fmt.Errorf("missing-evidence list references unknown evidence %s", id)
		}
		if e.State == evidence.StateAvailable {
			return fmt.Errorf("evidence %s is listed as missing but is available", id)
		}
		if e.RequestedBy == "" {
			ownMissing = append(ownMissing, id)
		}
	}
	if err := checkText("next step", b.NextStep.Summary, nil, false); err != nil {
		return err
	}
	switch b.NextStep.Kind {
	case playbook.StepAction:
		own := 0
		for _, e := range b.Evidence {
			if e.RequestedBy != "" {
				continue
			}
			own++
			if e.State != evidence.StateAvailable {
				return fmt.Errorf("an action cannot be proposed while evidence %s is %s", e.ID, e.State)
			}
		}
		switch {
		case own == 0:
			return fmt.Errorf("an action cannot be proposed without evidence")
		case len(ownMissing) > 0:
			return fmt.Errorf("an action cannot be proposed while evidence is missing: %v", ownMissing)
		case b.NextStep.Withheld:
			if b.NextStep.ID == "" || b.NextStep.Action != nil || b.NextStep.Verify != nil {
				return fmt.Errorf("a withheld action must name its ID and carry no typed action or verification")
			}
		case b.NextStep.Action == nil || b.NextStep.Action.ID != b.NextStep.ID:
			return fmt.Errorf("action step %q has no matching typed action", b.NextStep.ID)
		}
		if b.RunbookRef == nil {
			return fmt.Errorf("action step %q has no procedure reference", b.NextStep.ID)
		}
	case playbook.StepQuery:
		if b.NextStep.Withheld {
			return fmt.Errorf("only an action step can be withheld")
		}
		if b.NextStep.ID == "" || b.NextStep.Action != nil {
			return fmt.Errorf("query step must name a query and carry no action")
		}
	case playbook.StepNone:
		if b.NextStep.Withheld {
			return fmt.Errorf("only an action step can be withheld")
		}
		if b.NextStep.Action != nil {
			return fmt.Errorf("a brief without a next step must carry no action")
		}
	default:
		return fmt.Errorf("unknown next step kind %q", b.NextStep.Kind)
	}
	if len(b.HistoryRefs) > 0 {
		return fmt.Errorf("history references need a verified outcome record; none are supported yet")
	}
	switch b.TimelineState {
	case "", TimelineTruncated:
	case TimelineUnavailable:
		if len(b.Timeline) > 0 {
			return fmt.Errorf("a timeline that could not be read holds %d events", len(b.Timeline))
		}
	default:
		return fmt.Errorf("unknown timeline state %q", b.TimelineState)
	}
	return nil
}

// validateAssessment checks the model's text like the rest of the brief, but
// stricter about numbers: it may state none at all, not even one of a record
// it cites (row labels apart). Each hypothesis cites available records, and
// each record read for the assessment names who asked for it.
func validateAssessment(b Brief, byID map[string]evidence.Evidence) error {
	for _, e := range b.Evidence {
		switch e.RequestedBy {
		case "", RequestedByPlaybook, RequestedByModel:
		default:
			return fmt.Errorf("evidence %s was requested by %q", e.ID, e.RequestedBy)
		}
	}
	a := b.Assessment
	if a == nil {
		return nil
	}
	if a.Withheld && (a.Unavailable != "" || len(a.Hypotheses) > 0) {
		return fmt.Errorf("a withheld assessment shows nothing")
	}
	if a.Unavailable != "" && len(a.Hypotheses) > 0 {
		return fmt.Errorf("an unavailable assessment holds hypotheses")
	}
	for _, h := range a.Hypotheses {
		if len(h.EvidenceRefs) == 0 {
			return fmt.Errorf("assessment %q cites no evidence", h.Text)
		}
		var cited []evidence.Evidence
		for _, ref := range h.EvidenceRefs {
			e, ok := byID[ref]
			if !ok {
				return fmt.Errorf("assessment references unknown evidence %s", ref)
			}
			if e.State != evidence.StateAvailable {
				return fmt.Errorf("assessment rests on evidence %s, which is %s", ref, e.State)
			}
			cited = append(cited, e)
		}
		if !FreeOfNumbers(StripLabels(h.Text, cited)) {
			return fmt.Errorf("assessment states a number: %q", h.Text)
		}
	}
	return nil
}

// Render validates the brief and renders it as plain text. All times are UTC.
func Render(b Brief) (string, error) {
	if err := Validate(b); err != nil {
		return "", fmt.Errorf("brief rejected: %w", err)
	}
	const stamp = "2006-01-02T15:04:05Z"

	var w strings.Builder
	if b.Notice != "" {
		fmt.Fprintf(&w, "Notice: %s\n\n", b.Notice)
	}
	a := b.Alert
	fmt.Fprintf(&w, "Incident: %s · %s · %s\n", a.Alertname, a.Service, a.Environment)
	switch {
	case a.Status == StatusResolved && !a.EndsAt.IsZero():
		fmt.Fprintf(&w, "Alert: fired at %s, resolved at %s, evaluated at %s\n\n",
			a.StartsAt.UTC().Format(stamp), a.EndsAt.UTC().Format(stamp), a.ReceivedAt.UTC().Format(stamp))
	case a.Status == StatusResolved:
		fmt.Fprintf(&w, "Alert: fired at %s, resolved, evaluated at %s\n\n",
			a.StartsAt.UTC().Format(stamp), a.ReceivedAt.UTC().Format(stamp))
	default:
		fmt.Fprintf(&w, "Alert: %s since %s, evaluated at %s\n\n", a.Status,
			a.StartsAt.UTC().Format(stamp), a.ReceivedAt.UTC().Format(stamp))
	}

	fmt.Fprintf(&w, "Impact: %s", ImpactText(b))
	w.WriteString("\n\nFacts:")
	if len(b.Facts) == 0 {
		w.WriteString(" none")
	}
	w.WriteString("\n")
	for _, f := range b.Facts {
		fmt.Fprintf(&w, "- %s\n", FactText(b, f))
	}

	w.WriteString("\nHypothesis:")
	if len(b.Hypotheses) == 0 {
		w.WriteString(" none")
	}
	for _, h := range b.Hypotheses {
		fmt.Fprintf(&w, " %s", HypothesisText(h))
	}
	if a := b.Assessment; a != nil {
		fmt.Fprintf(&w, "\n\n%s", AssessmentHeading(a))
		for _, h := range a.Hypotheses {
			fmt.Fprintf(&w, "\n- %s", HypothesisText(h))
		}
	}
	w.WriteString("\n\nMissing evidence:")
	if len(b.MissingEvidence) == 0 {
		w.WriteString(" none")
	}
	w.WriteString("\n")
	for _, id := range b.MissingEvidence {
		fmt.Fprintf(&w, "- %s\n", MissingText(b, id))
	}

	// Event text comes from the cluster as written; it is not measured data.
	w.WriteString("\nTimeline:")
	switch {
	case b.TimelineState == TimelineUnavailable:
		w.WriteString(" not available\nThe Kubernetes event list could not be read, so events are not shown.")
	case len(b.Timeline) > 0:
		w.WriteString(" recorded event text, not verified against evidence")
	case b.TimelineState == TimelineTruncated:
		w.WriteString(" none found")
	default:
		w.WriteString(" none")
	}
	if b.TimelineState == TimelineTruncated {
		w.WriteString("\nThe timeline may be incomplete: the namespace held more than 2,000 events; the events found are shown.")
	}
	w.WriteString("\n")
	for _, e := range b.Timeline {
		fmt.Fprintf(&w, "- %s UTC %s %s: %s\n", e.T.UTC().Format("15:04"), e.Kind, e.Object, e.Message)
	}

	if r := b.RunbookRef; r != nil {
		where := r.Revision
		if r.Path != "" {
			where = r.Path + " @ " + r.Revision
		}
		fmt.Fprintf(&w, "\nProcedure: %s v%d (%s)\n", r.ID, r.Version, where)
	} else {
		w.WriteString("\nProcedure: no matching procedure.\n")
	}
	w.WriteString("History: No verified precedent.\n")

	fmt.Fprintf(&w, "\nNext step: %s", strings.Join(NextStepText(b), "\n"))

	w.WriteString("\n\nEvidence:")
	if len(b.Evidence) == 0 {
		w.WriteString(" none")
	}
	w.WriteString("\n")
	for _, e := range b.Evidence {
		fmt.Fprintf(&w, "%s %s %s%s", e.ID, e.QueryID, e.State, classNote(e))
		if e.State == evidence.StateAvailable {
			fmt.Fprintf(&w, " %s observed %s", measured(e), e.ObservedAt.UTC().Format(stamp))
		}
		fmt.Fprintf(&w, " window %s/%s %s%s\n", e.Start.UTC().Format(stamp), e.End.UTC().Format(stamp), e.Link, readNote(e))
	}
	return w.String(), nil
}

// The helpers below word the parts of a brief that other renderers show too.
// Each returns one line without a trailing newline; b is a validated brief.

// ImpactText is the impact statement followed by the measured change when the
// impact references its baseline and symptom.
func ImpactText(b Brief) string {
	out := b.Impact.Label
	if len(b.Impact.EvidenceRefs) == 2 {
		base, sym := evidenceByID(b, b.Impact.EvidenceRefs[0]), evidenceByID(b, b.Impact.EvidenceRefs[1])
		name := sym.QueryID
		for _, f := range b.Facts {
			if len(f.EvidenceRefs) == 1 && f.EvidenceRefs[0] == sym.ID {
				name = lowerFirst(f.Label)
			}
		}
		out += fmt.Sprintf(" Between %s and %s UTC %s changed from %s to %s%s.",
			base.ObservedAt.UTC().Format("15:04"), sym.ObservedAt.UTC().Format("15:04"),
			name, measured(base), measured(sym), refs(b.Impact.EvidenceRefs))
	} else if b.RunbookRef != nil {
		out += " The size of the impact is not established."
	}
	return out
}

// FactText is a fact with its measurement, evidence IDs and who asked for the
// record: "Label: 240 s (09:51:00–10:06:00 UTC) [E1]".
func FactText(b Brief, f Fact) string {
	e := evidenceByID(b, f.EvidenceRefs[0])
	if isTable(e) {
		return fmt.Sprintf("%s: %s%s%s", f.Label, measured(e), refs(f.EvidenceRefs), readNote(e))
	}
	return fmt.Sprintf("%s: %s (%s–%s UTC)%s%s", f.Label, measured(e),
		e.Start.UTC().Format("15:04:05"), e.End.UTC().Format("15:04:05"), refs(f.EvidenceRefs), readNote(e))
}

// HypothesisText is a hypothesis followed by the evidence IDs it rests on.
func HypothesisText(h Hypothesis) string { return h.Text + refs(h.EvidenceRefs) }

// AssessmentHeading is the line that introduces the model's assessment, or
// says why there is none to show.
func AssessmentHeading(a *Assessment) string {
	switch {
	case a.Withheld:
		return "Model assessment: withheld (the stored record failed its checks)."
	case a.Unavailable != "":
		return fmt.Sprintf("Model assessment: not available (%s).", a.Unavailable)
	}
	return fmt.Sprintf("Model assessment (%s; not verified, may be wrong):", a.Model)
}

// MissingText names a record that could not be read and its state. The
// source's raw error text is deliberately not shown; a live source's error
// class is.
func MissingText(b Brief, id string) string {
	e := evidenceByID(b, id)
	return fmt.Sprintf("%s %s: %s%s%s", id, e.QueryID, e.State, classNote(e), readNote(e))
}

// NextStepText is the recommended step: one line, and a second with the
// checks when an action carries them.
func NextStepText(b Brief) []string {
	switch b.NextStep.Kind {
	case playbook.StepAction:
		if b.NextStep.Withheld {
			return []string{fmt.Sprintf("Recorded action %s; its details are not shown because the procedure changed since this incident was investigated.", b.NextStep.ID)}
		}
		act := b.NextStep.Action
		// The target comes from the playbook; the alert's labels do not name it.
		line := fmt.Sprintf("Proposed change: %s %s %d → %d (action %s", act.Type, act.Target, act.From, act.To, act.ID)
		if act.RequiresApproval {
			line += "; requires approval"
		}
		note := b.ExecutionNote
		if note == "" {
			note = "replay does not execute it"
		}
		line += fmt.Sprintf("; %s).", note)
		if v := b.NextStep.Verify; v != nil && len(v.Checks) > 0 {
			return []string{line, fmt.Sprintf("Verify within %s: %s.", v.Within, strings.Join(v.Checks, ", "))}
		}
		return []string{line}
	case playbook.StepQuery:
		return []string{fmt.Sprintf("%s (query %s).", b.NextStep.Summary, b.NextStep.ID)}
	}
	return []string{"none."}
}

// evidenceByID is the record Validate checked for id: the last one with it.
func evidenceByID(b Brief, id string) evidence.Evidence {
	for i := len(b.Evidence) - 1; i >= 0; i-- {
		if b.Evidence[i].ID == id {
			return b.Evidence[i]
		}
	}
	return evidence.Evidence{}
}

func refs(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return " [" + strings.Join(ids, ", ") + "]"
}

// measured is a record's value with its unit, or a table's rows.
func measured(e evidence.Evidence) string {
	if !isTable(e) {
		return formatValue(e.Value) + " " + e.Unit
	}
	rows := make([]string, len(e.Rows))
	for i, r := range e.Rows {
		rows[i] = r.Label + " " + formatValue(r.Value)
	}
	out := strings.Join(rows, ", ") + " " + e.Unit
	if e.Truncated {
		out += " (more not shown)"
	}
	return out
}

// renderedText lists every string Render prints as given.
func (b Brief) renderedText() []string {
	a := b.Alert
	out := []string{b.Notice, b.ExecutionNote, a.Alertname, a.Service, a.Environment, a.Status, b.Impact.Label, b.NextStep.ID, b.NextStep.Summary}
	for _, f := range b.Facts {
		out = append(out, f.Label)
	}
	for _, h := range b.Hypotheses {
		out = append(out, h.Text)
	}
	for _, e := range b.Timeline {
		out = append(out, e.Kind, e.Object, e.Message)
	}
	for _, e := range b.Evidence {
		out = append(out, e.ID, e.QueryID, e.Unit, e.Link, e.ErrorClass)
		for _, r := range e.Rows {
			out = append(out, r.Label)
		}
	}
	if a := b.Assessment; a != nil {
		out = append(out, a.Model, a.Unavailable)
		for _, h := range a.Hypotheses {
			out = append(out, h.Text)
		}
	}
	if r := b.RunbookRef; r != nil {
		out = append(out, r.ID, r.Path, r.Revision)
	}
	if act := b.NextStep.Action; act != nil {
		out = append(out, act.ID, act.Type, act.Target)
	}
	if v := b.NextStep.Verify; v != nil {
		out = append(out, v.Within)
		out = append(out, v.Checks...)
	}
	return out
}

// readNote says who asked for a record read for the assessment.
func readNote(e evidence.Evidence) string {
	switch e.RequestedBy {
	case RequestedByPlaybook:
		return " (read because the playbook asked)"
	case RequestedByModel:
		return " (requested by the model)"
	}
	return ""
}

// classNote is the error class of a failed live read, e.g. " (timeout)".
func classNote(e evidence.Evidence) string {
	if e.State != evidence.StateError || e.ErrorClass == "" {
		return ""
	}
	return " (" + e.ErrorClass + ")"
}

func lowerFirst(s string) string {
	r := []rune(s)
	if len(r) > 0 {
		r[0] = unicode.ToLower(r[0])
	}
	return string(r)
}
