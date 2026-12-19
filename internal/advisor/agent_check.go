package advisor

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
)

// confidences are the levels a hypothesis of the agent may carry, lowest
// first: the enum of the conclude schema and the values the API stores.
var confidences = []string{"low", "medium", "high"}

// agentID matches the ID of a record or a log excerpt standing as its own
// token in the agent's text, in either case: E…, T… or L….
var agentID = regexp.MustCompile(`(?i)\b[ELT][0-9]+\b`)

// The rules for the agent's texts. They are the two-step rule with the
// triage and excerpt IDs recognised in the text; an answer may also cite
// nothing and be longer.
var (
	agentText  = textRule{ids: agentID, minCited: 1, maxText: MaxText}
	answerText = textRule{ids: agentID, minCited: 0, maxText: MaxAnswerText}
)

// EchoWords is how many words in a row a text of the model may not share with
// a sample of a log excerpt. Log text is the workload's: it is printed under
// its own untrusted heading and never sent to Slack, so a text that repeats a
// line of it must not take it where the assessment goes. A shorter run is
// allowed: a text about a log line cannot avoid every word of it.
const EchoWords = 5

// echoes reports whether text repeats EchoWords or more words in a row of a
// sample in logs. Words are compared without case and without what stands
// between them (see words), so punctuation, spacing, capitals and numbers
// left out do not hide a repeated line.
func echoes(text string, logs []LogExcerpt) bool {
	said := words(text)
	if len(said) < EchoWords {
		return false
	}
	for _, l := range logs {
		for _, p := range l.Patterns {
			sample := words(p.Sample)
			for i := 0; i+EchoWords <= len(sample); i++ {
				for j := 0; j+EchoWords <= len(said); j++ {
					if slices.Equal(sample[i:i+EchoWords], said[j:j+EchoWords]) {
						return true
					}
				}
			}
		}
	}
	return false
}

// unspaced are scripts written without spaces between words: each of their
// characters counts as a word, or a whole sentence would be one.
var unspaced = []*unicode.RangeTable{unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar}

// words splits s into its runs of letters, in lower case. Digits stand
// between words like punctuation: a text that passes the checks holds none,
// so a log line would otherwise be repeated unnoticed with its numbers left
// out.
func words(s string) []string {
	var out []string
	var w []rune
	flush := func() {
		if len(w) > 0 {
			out = append(out, string(w))
			w = w[:0]
		}
	}
	for _, r := range s {
		switch {
		case unicode.In(r, unspaced...):
			flush()
			out = append(out, string(r))
		case unicode.IsLetter(r):
			w = append(w, unicode.ToLower(r))
		default:
			flush()
		}
	}
	flush()
	return out
}

// CheckConclusion keeps the hypotheses and the ruled-out explanations that
// pass every check, in order, and counts the rest of both in Dropped. Only
// the first MaxHypotheses hypotheses and the first MaxRuledOut explanations
// are checked. Each is checked as CheckHypotheses checks a hypothesis, with
// three differences: it may also cite the excerpts in logs (those the model
// was shown; none when it saw no logs), the IDs its text may only name when
// it cites them are those of records and excerpts alike (E…, T…, L…), and it
// is dropped when its text repeats EchoWords or more words in a row of a
// sample of logs or of unshown, whatever it cites. unshown are the stored
// excerpts the model was not shown: it cannot have copied them, but a text
// that happens to repeat one would still be taken for log text wherever the
// stored assessment is read back, where what was shown is no longer known. A
// hypothesis must also carry a confidence of low, medium or high. A record in
// ev that is not available is never citeable, whatever logs holds.
func CheckConclusion(hypotheses []Rated, ruledOut []Hypothesis, ev []evidence.Evidence, logs, unshown []LogExcerpt) Conclusion {
	byID := recordsByID(ev)
	var c Conclusion
	for i, h := range hypotheses {
		if i >= MaxHypotheses || !slices.Contains(confidences, h.Confidence) || agentText.check(h.Hypothesis, byID, logs, unshown) != nil {
			c.Dropped++
			continue
		}
		c.Hypotheses = append(c.Hypotheses, Rated{Hypothesis: clone(h.Hypothesis), Confidence: h.Confidence})
	}
	for i, h := range ruledOut {
		if i >= MaxRuledOut || agentText.check(h, byID, logs, unshown) != nil {
			c.Dropped++
			continue
		}
		c.RuledOut = append(c.RuledOut, clone(h))
	}
	return c
}

// CheckAnswer accepts an answer to a question only when it passes the checks
// of a hypothesis of the agent (CheckConclusion), except that it may cite no
// record and may be MaxAnswerText characters long. The error says which check
// failed without repeating the answer.
func CheckAnswer(a Answer, ev []evidence.Evidence, logs, unshown []LogExcerpt) error {
	return answerText.check(Hypothesis(a), recordsByID(ev), logs, unshown)
}

// CleanQuestion is a person's question as the model is asked it: printable,
// on one line, runs of spaces joined, and cut to MaxQuestion characters. It
// is "" when nothing is left.
func CleanQuestion(q string) string {
	q = strings.Join(strings.Fields(kube.Printable(q)), " ")
	if r := []rune(q); len(r) > MaxQuestion {
		q = strings.TrimSpace(string(r[:MaxQuestion]))
	}
	return q
}

func recordsByID(ev []evidence.Evidence) map[string]evidence.Evidence {
	byID := make(map[string]evidence.Evidence, len(ev))
	for _, e := range ev {
		byID[e.ID] = e
	}
	return byID
}

func clone(h Hypothesis) Hypothesis {
	return Hypothesis{Text: h.Text, Evidence: append([]string(nil), h.Evidence...)}
}

// logIDs lists the IDs of the excerpts the model is shown, in order.
func logIDs(logs []LogExcerpt) []string {
	var ids []string
	for _, l := range logs {
		ids = append(ids, l.ID)
	}
	return ids
}
