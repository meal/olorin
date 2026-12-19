package advisor

import (
	"context"

	"github.com/meal/olorin/internal/evidence"
)

// The agent's steps: the schema name of each request and the Step of an
// Exchange. Plan asks which reads to make next, Conclude asks for the
// explanation, Answer answers a person's question about an incident.
const (
	StepPlan     = "plan"
	StepConclude = "conclude"
	StepAnswer   = "answer"
)

// Limits on what the agent may return.
const (
	MaxRuledOut   = 3
	MaxQuestion   = 500 // characters of a question
	MaxAnswerText = 600 // characters of an answer
)

// Finding is a triage finding as the model is told it: the fixed sentence and
// the triage records it follows from.
type Finding struct {
	Text     string
	Evidence []string
}

// LogPattern is a group of similar log lines and the newest of them.
type LogPattern struct {
	Count  int
	Sample string
}

// LogExcerpt is a log excerpt as the model is shown it. Only available
// excerpts are passed. Its samples are untrusted text.
type LogExcerpt struct {
	ID, Pod, Container string
	Previous           bool
	Lines              int
	Patterns           []LogPattern
}

// AgentInput is everything an agent request is built from. Input.Evidence
// holds every record read so far: the investigation's (E…), the triage
// records (T…) and the reads made for the assessment. Input.Describe must
// also describe the triage queries. Input.MaxReads is how many reads the
// model may choose in this round.
type AgentInput struct {
	Input
	Findings []Finding
	// Logs is empty unless the configuration lets the model see excerpts.
	Logs []LogExcerpt
	// LogsNotShown are the stored excerpts the model is not shown. No
	// request is built from them and none can be cited; they are here only
	// so that a text of the model which repeats a line of one is dropped
	// like one that repeats a line it was shown (CheckConclusion).
	LogsNotShown []LogExcerpt
	// Round is the 1-based round of Plan; MaxRounds the last one.
	Round, MaxRounds int
}

// Rated is a hypothesis with the agent's own confidence in it: low, medium
// or high.
type Rated struct {
	Hypothesis
	Confidence string
}

// Conclusion is the agent's checked explanation. Dropped counts the
// hypotheses and ruled-out explanations that failed the checks.
type Conclusion struct {
	Hypotheses []Rated
	RuledOut   []Hypothesis
	Dropped    int
}

// Answer is the model's checked answer to a question: text without numbers
// and the available records it cites (possibly none).
type Answer struct {
	Text     string
	Evidence []string
}

// Plan asks which of in.Unread to read next, at most in.MaxReads, and whether
// the model has read enough. With nothing unread, or no read left to choose,
// it makes no call and reports done. An answer that names an ID not offered,
// or one twice, or more than in.MaxReads, is bad_response. An answer that
// chooses nothing is done whatever it says: another round would show the
// model nothing new.
func (c *Client) Plan(ctx context.Context, in AgentInput) (reads []string, done bool, err *Error) {
	reads, done, _, err = c.plan(ctx, in)
	return reads, done, err
}

// Conclude asks for one to three hypotheses, each with a confidence, and up
// to MaxRuledOut explanations the evidence speaks against. Every one is
// checked like a two-step hypothesis; a hypothesis must also carry a known
// confidence. Records it may cite: the available ones in in.Evidence and the
// excerpts in in.Logs. With no available record it makes no call.
func (c *Client) Conclude(ctx context.Context, in AgentInput) (Conclusion, *Error) {
	out, _, err := c.conclude(ctx, in)
	return out, err
}

// Answer asks the model a person's question about the incident in in. The
// answer is checked like a hypothesis, except that it may cite no record and
// may be MaxAnswerText characters long. An answer that fails is
// bad_response, and so is a question of which nothing is left once it is
// cleaned (CleanQuestion); no call is made for one.
func (c *Client) Answer(ctx context.Context, in AgentInput, question string) (Answer, *Error) {
	out, _, err := c.answer(ctx, in, question)
	return out, err
}

func (c *Client) plan(ctx context.Context, in AgentInput) ([]string, bool, *exchange, *Error) {
	if len(in.Unread) == 0 || in.MaxReads < 1 {
		return nil, true, nil, nil
	}
	body, err := planRequest(c.Model, c.Reasoning.Agent, in)
	if err != nil {
		return nil, false, nil, fail(evidence.ClassBadResponse, "build request: %v", err)
	}
	var out struct {
		Reads *[]string `json:"reads"`
		Done  *bool     `json:"done"`
	}
	ex, aerr := c.call(ctx, StepPlan, body, &out)
	if aerr != nil {
		return nil, false, nil, aerr
	}
	if out.Reads == nil || out.Done == nil {
		return nil, false, nil, fail(evidence.ClassBadResponse, "the answer lacks reads or done")
	}
	reads, err := CheckReads(*out.Reads, in.Input)
	if err != nil {
		return nil, false, nil, fail(evidence.ClassBadResponse, "%v", err)
	}
	return reads, *out.Done || len(reads) == 0, ex, nil
}

func (c *Client) conclude(ctx context.Context, in AgentInput) (Conclusion, *exchange, *Error) {
	if len(availableIDs(in.Evidence)) == 0 {
		return Conclusion{}, nil, nil
	}
	body, err := concludeRequest(c.Model, c.Reasoning.Agent, in)
	if err != nil {
		return Conclusion{}, nil, fail(evidence.ClassBadResponse, "build request: %v", err)
	}
	// A hypothesis without a confidence decodes to "" and is dropped by the
	// check; one with a field of another name fails the strict decoding.
	var out struct {
		Hypotheses *[]struct {
			Text       string   `json:"text"`
			Evidence   []string `json:"evidence"`
			Confidence string   `json:"confidence"`
		} `json:"hypotheses"`
		RuledOut *[]Hypothesis `json:"ruledOut"`
	}
	ex, aerr := c.call(ctx, StepConclude, body, &out)
	if aerr != nil {
		return Conclusion{}, nil, aerr
	}
	if out.Hypotheses == nil || out.RuledOut == nil {
		return Conclusion{}, nil, fail(evidence.ClassBadResponse, "the answer lacks hypotheses or ruledOut")
	}
	rated := make([]Rated, len(*out.Hypotheses))
	for i, h := range *out.Hypotheses {
		rated[i] = Rated{Hypothesis: Hypothesis{Text: h.Text, Evidence: h.Evidence}, Confidence: h.Confidence}
	}
	return CheckConclusion(rated, *out.RuledOut, in.Evidence, in.Logs, in.LogsNotShown), ex, nil
}

func (c *Client) answer(ctx context.Context, in AgentInput, question string) (Answer, *exchange, *Error) {
	body, err := answerRequest(c.Model, c.Reasoning.Agent, in, question)
	if err != nil {
		return Answer{}, nil, fail(evidence.ClassBadResponse, "build request: %v", err)
	}
	var out struct {
		Answer   *string   `json:"answer"`
		Evidence *[]string `json:"evidence"`
	}
	ex, aerr := c.call(ctx, StepAnswer, body, &out)
	if aerr != nil {
		return Answer{}, nil, aerr
	}
	if out.Answer == nil || out.Evidence == nil {
		return Answer{}, nil, fail(evidence.ClassBadResponse, "the answer lacks answer or evidence")
	}
	a := Answer{Text: *out.Answer, Evidence: append([]string(nil), *out.Evidence...)}
	if err := CheckAnswer(a, in.Evidence, in.Logs, in.LogsNotShown); err != nil {
		return Answer{}, nil, fail(evidence.ClassBadResponse, "%v", err)
	}
	return a, ex, nil
}
