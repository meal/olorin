package advisor

import (
	"regexp"
	"slices"
	"strings"

	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
)

// confidences are the levels a hypothesis of the agent may carry, lowest
// first: the enum of the conclude schema and the values the API stores.
var confidences = []string{"low", "medium", "high"}

// agentID matches the ID of a record or a log excerpt standing as its own
// token in the agent's text: E…, T… or L….
var agentID = regexp.MustCompile(`\b[ELT][0-9]+\b`)

// The rules for the agent's texts. They are the two-step rule with the
// triage and excerpt IDs recognised in the text; an answer may also cite
// nothing and be longer.
var (
	agentText  = textRule{ids: agentID, minCited: 1, maxText: MaxText}
	answerText = textRule{ids: agentID, minCited: 0, maxText: MaxAnswerText}
)

// CheckConclusion keeps the hypotheses and the ruled-out explanations that
// pass every check, in order, and counts the rest of both in Dropped. Only
// the first MaxHypotheses hypotheses and the first MaxRuledOut explanations
// are checked. Each is checked as CheckHypotheses checks a hypothesis, with
// two differences: it may also cite the excerpts in logIDs (those the model
// was shown; none when it saw no logs), and the IDs its text may only name
// when it cites them are those of records and excerpts alike (E…, T…, L…). A
// hypothesis must also carry a confidence of low, medium or high. A record in
// ev that is not available is never citeable, whatever logIDs holds.
func CheckConclusion(hypotheses []Rated, ruledOut []Hypothesis, ev []evidence.Evidence, logIDs []string) Conclusion {
	byID := recordsByID(ev)
	var c Conclusion
	for i, h := range hypotheses {
		if i >= MaxHypotheses || !slices.Contains(confidences, h.Confidence) || agentText.check(h.Hypothesis, byID, logIDs) != nil {
			c.Dropped++
			continue
		}
		c.Hypotheses = append(c.Hypotheses, Rated{Hypothesis: clone(h.Hypothesis), Confidence: h.Confidence})
	}
	for i, h := range ruledOut {
		if i >= MaxRuledOut || agentText.check(h, byID, logIDs) != nil {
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
func CheckAnswer(a Answer, ev []evidence.Evidence, logIDs []string) error {
	return answerText.check(Hypothesis(a), recordsByID(ev), logIDs)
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
