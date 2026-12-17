package advisor

import "context"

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
// the model has read enough. With nothing unread it makes no call and reports
// done. An answer that names an ID not offered, or one twice, is
// bad_response.
func (c *Client) Plan(_ context.Context, _ AgentInput) (reads []string, done bool, err *Error) {
	return nil, true, fail("bad_response", "the agent is not implemented")
}

// Conclude asks for one to three hypotheses, each with a confidence, and up
// to MaxRuledOut explanations the evidence speaks against. Every one is
// checked like a two-step hypothesis; a hypothesis must also carry a known
// confidence. Records it may cite: the available ones in in.Evidence and the
// excerpts in in.Logs. With no available record it makes no call.
func (c *Client) Conclude(_ context.Context, _ AgentInput) (Conclusion, *Error) {
	return Conclusion{}, fail("bad_response", "the agent is not implemented")
}

// Answer asks the model a person's question about the incident in in. The
// answer is checked like a hypothesis, except that it may cite no record and
// may be MaxAnswerText characters long. An answer that fails is
// bad_response.
func (c *Client) Answer(_ context.Context, _ AgentInput, _ string) (Answer, *Error) {
	return Answer{}, fail("bad_response", "the agent is not implemented")
}

// AgentPromptRevision identifies the agent's system prompts, schema templates
// and message layout, as PromptRevision does for the two-step assessment. The
// two never share a part: changing the agent's wording leaves PromptRevision
// and the two-step recordings untouched.
func AgentPromptRevision() string { return "" }
