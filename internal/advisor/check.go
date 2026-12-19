package advisor

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/evidence"
)

// Limits on what the model may return.
const (
	MaxHypotheses = 3
	MaxText       = 300 // characters of one hypothesis
	MaxCitations  = 16  // records one hypothesis may cite
)

// Hypothesis is one explanation the model offered and the records it rests on.
type Hypothesis struct {
	Text     string   `json:"text"`
	Evidence []string `json:"evidence"`
}

// CheckReads accepts the model's chosen reads only when every ID was offered,
// none repeats and there are at most in.MaxReads. An empty list is valid.
func CheckReads(got []string, in Input) ([]string, error) {
	if len(got) > in.MaxReads {
		return nil, fmt.Errorf("%d reads chosen, at most %d allowed", len(got), in.MaxReads)
	}
	offered := make(map[string]bool, len(in.Unread))
	for _, q := range in.Unread {
		offered[q.ID] = true
	}
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		if !offered[id] {
			return nil, fmt.Errorf("read %q was not offered", id)
		}
		if seen[id] {
			return nil, fmt.Errorf("read %q chosen twice", id)
		}
		seen[id] = true
	}
	return append([]string(nil), got...), nil
}

// CheckHypotheses keeps the hypotheses that pass every check, in order, and
// counts the rest. Only the first MaxHypotheses are checked; any beyond are
// dropped. A hypothesis passes when it cites at least one and at most
// MaxCitations records, none twice, and every cited record exists in ev and
// is available, every evidence ID its text
// mentions is one it cites, and its text is non-blank,
// valid printable UTF-8 of at most MaxText characters, and states no number
// (brief.FreeOfNumbers) once the row labels of the tables it cites are removed.
func CheckHypotheses(got []Hypothesis, ev []evidence.Evidence) (kept []Hypothesis, dropped int) {
	byID := make(map[string]evidence.Evidence, len(ev))
	for _, e := range ev {
		byID[e.ID] = e
	}
	for i, h := range got {
		if i >= MaxHypotheses || !passes(h, byID) {
			dropped++
			continue
		}
		kept = append(kept, Hypothesis{Text: h.Text, Evidence: append([]string(nil), h.Evidence...)})
	}
	return kept, dropped
}

func passes(h Hypothesis, byID map[string]evidence.Evidence) bool {
	return twoStepText.check(h, byID, nil, nil) == nil
}

// textRule is where the checks of the model's texts differ: which tokens are
// record IDs, how many records a text must cite and how long it may be.
type textRule struct {
	ids      *regexp.Regexp // a record ID standing as its own token in text, in either case
	minCited int
	maxText  int // characters
}

// twoStepText is the rule for a hypothesis of the two-step assessment.
var twoStepText = textRule{ids: mentionedID, minCited: 1, maxText: MaxText}

// check says why h fails, nil when it passes. byID holds the records h may
// cite when they are available; also lists IDs that may be cited without
// being a record (log excerpts). A record of byID is never citeable through
// also. logs are the excerpts h may cite; h must not repeat their text, nor
// that of unshown, which it may not cite (echoes). The two-step rule has
// neither. The reason names IDs and limits, never the model's text; an ID the
// model made up is shown cut.
func (r textRule) check(h Hypothesis, byID map[string]evidence.Evidence, logs, unshown []LogExcerpt) error {
	also := logIDs(logs)
	if n := len(h.Evidence); n < r.minCited || n > MaxCitations {
		return fmt.Errorf("%d records cited, want %d to %d", n, r.minCited, MaxCitations)
	}
	cited := make([]evidence.Evidence, 0, len(h.Evidence))
	for i, id := range h.Evidence {
		if slices.Contains(h.Evidence[:i], id) {
			return fmt.Errorf("%q cited twice", cut([]byte(id)))
		}
		e, ok := byID[id]
		switch {
		case ok && e.State == evidence.StateAvailable:
			cited = append(cited, e)
		case !ok && slices.Contains(also, id):
		default:
			return fmt.Errorf("%q is not an available record", cut([]byte(id)))
		}
	}
	t := h.Text
	for _, id := range r.ids.FindAllString(t, -1) {
		if !slices.Contains(h.Evidence, strings.ToUpper(id)) {
			return fmt.Errorf("the text names %s, which it does not cite", cut([]byte(id)))
		}
	}
	if strings.TrimSpace(t) == "" || !utf8.ValidString(t) {
		return errors.New("the text is blank or not valid UTF-8")
	}
	if n := utf8.RuneCountInString(t); n > r.maxText {
		return fmt.Errorf("the text has %d characters, at most %d allowed", n, r.maxText)
	}
	for _, c := range t {
		if !unicode.IsPrint(c) {
			return errors.New("the text holds a character that is not printable")
		}
	}
	if !brief.FreeOfNumbers(brief.StripLabels(t, cited)) {
		return errors.New("the text states a number")
	}
	if echoes(t, logs) || echoes(t, unshown) {
		return fmt.Errorf("the text repeats %d or more words in a row of a log excerpt", EchoWords)
	}
	return nil
}

// mentionedID matches an evidence ID standing as its own token in text, in
// either case: "e9" names E9 as "E9" does, and a text may name a record only
// when it cites it. The ID is compared in upper case.
var mentionedID = regexp.MustCompile(`(?i)\bE[0-9]+\b`)

// NextID returns "E<n+1>" for the highest E<n> among ev, "E1" when there is
// none. Capture and the advice controller both number new records with it,
// one read at a time, in the order the model listed them, so a recorded
// hypothesis cites the same record live.
func NextID(ev []evidence.Evidence) string {
	highest := 0
	for _, e := range ev {
		if n, err := strconv.Atoi(strings.TrimPrefix(e.ID, "E")); err == nil && strings.HasPrefix(e.ID, "E") && n > highest {
			highest = n
		}
	}
	return "E" + strconv.Itoa(highest+1)
}
