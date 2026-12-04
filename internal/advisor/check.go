package advisor

import (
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
	if len(h.Evidence) == 0 || len(h.Evidence) > MaxCitations {
		return false
	}
	cited := make([]evidence.Evidence, 0, len(h.Evidence))
	for i, id := range h.Evidence {
		e, ok := byID[id]
		if !ok || e.State != evidence.StateAvailable || slices.Contains(h.Evidence[:i], id) {
			return false
		}
		cited = append(cited, e)
	}
	t := h.Text
	for _, id := range mentionedID.FindAllString(t, -1) {
		if !slices.Contains(h.Evidence, id) {
			return false
		}
	}
	if strings.TrimSpace(t) == "" || !utf8.ValidString(t) || utf8.RuneCountInString(t) > MaxText {
		return false
	}
	for _, r := range t {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return brief.FreeOfNumbers(brief.StripLabels(t, cited))
}

// mentionedID matches an evidence ID standing as its own token in text.
var mentionedID = regexp.MustCompile(`\bE[0-9]+\b`)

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
