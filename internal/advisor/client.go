package advisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/tlsca"
)

// Size limits on an answer.
const (
	maxContent = 64 << 10 // bytes of message content
	maxBody    = 1 << 20  // bytes of response body
	maxDetail  = 512      // bytes of server text kept in Error.Detail
)

// Reasoning holds the reasoning_effort sent with each step; "" omits the
// field. Agent is sent with every call of the agent and of Answer.
type Reasoning struct{ Reads, Hypotheses, Agent string }

// Client calls one OpenAI-compatible chat-completion API.
type Client struct {
	URL, Model, TokenFile string // URL is the API base, e.g. http://host:11434/v1
	// CAFile is an optional PEM bundle of authorities the server's
	// certificate may be signed by, besides the system's. It is used only
	// when HTTP is nil.
	CAFile    string
	Reasoning Reasoning
	// HTTP is the client to send with; nil means a default one. Redirects are
	// never followed, whatever its policy.
	HTTP *http.Client
	// OnUsage, when set, is called with the step (StepReads, StepHypotheses
	// or one of the agent's) and the token counts of every response that reports
	// them, whether or not its answer then passes the checks.
	OnUsage func(step string, promptTokens, completionTokens int)
}

// Error is a failed call. Class is one of the evidence.Class* strings
// unreachable, timeout, bad_response or forbidden; Detail is for logs only and
// is never stored or rendered. Status is the HTTP status code when the server
// answered with one outside 2xx, else 0: it tells a server that failed from
// an answer that failed the checks, which share the class bad_response. The
// code is the server's, but a number only, so it may be shown.
type Error struct {
	Class, Detail string
	Status        int
}

func (e *Error) Error() string { return "advisor " + e.Class + ": " + e.Detail }

func fail(class, format string, args ...any) *Error {
	return &Error{Class: class, Detail: fmt.Sprintf(format, args...)}
}

// exchange is one call's request and response body as sent and received.
type exchange struct{ request, response []byte }

// ChooseReads asks which of in.Unread to read next and returns the checked
// IDs, in the model's order. With nothing unread it makes no call. An answer
// that fails CheckReads is bad_response.
func (c *Client) ChooseReads(ctx context.Context, in Input) ([]string, *Error) {
	reads, _, err := c.chooseReads(ctx, in)
	return reads, err
}

// Explain asks for hypotheses about in.Evidence and returns those that pass
// CheckHypotheses and the number dropped. With no available record it makes
// no call; the caller records that no evidence was available.
func (c *Client) Explain(ctx context.Context, in Input) (kept []Hypothesis, dropped int, err *Error) {
	kept, dropped, _, err = c.explain(ctx, in)
	return kept, dropped, err
}

func (c *Client) chooseReads(ctx context.Context, in Input) ([]string, *exchange, *Error) {
	if len(in.Unread) == 0 {
		return nil, nil, nil
	}
	body, err := readsRequest(c.Model, c.Reasoning.Reads, in)
	if err != nil {
		return nil, nil, fail(evidence.ClassBadResponse, "build request: %v", err)
	}
	var out struct {
		Reads *[]string `json:"reads"`
	}
	ex, aerr := c.call(ctx, StepReads, body, &out)
	if aerr != nil {
		return nil, nil, aerr
	}
	if out.Reads == nil {
		return nil, nil, fail(evidence.ClassBadResponse, "the answer has no reads")
	}
	reads, err := CheckReads(*out.Reads, in)
	if err != nil {
		return nil, nil, fail(evidence.ClassBadResponse, "%v", err)
	}
	return reads, ex, nil
}

func (c *Client) explain(ctx context.Context, in Input) ([]Hypothesis, int, *exchange, *Error) {
	if len(availableIDs(in.Evidence)) == 0 {
		return nil, 0, nil, nil
	}
	body, err := hypothesesRequest(c.Model, c.Reasoning.Hypotheses, in)
	if err != nil {
		return nil, 0, nil, fail(evidence.ClassBadResponse, "build request: %v", err)
	}
	var out struct {
		Hypotheses *[]Hypothesis `json:"hypotheses"`
	}
	ex, aerr := c.call(ctx, StepHypotheses, body, &out)
	if aerr != nil {
		return nil, 0, nil, aerr
	}
	if out.Hypotheses == nil {
		return nil, 0, nil, fail(evidence.ClassBadResponse, "the answer has no hypotheses")
	}
	kept, dropped := CheckHypotheses(*out.Hypotheses, in.Evidence)
	return kept, dropped, ex, nil
}

// completionResponse is the part of a chat-completion response read here.
// Any other field, such as a message's reasoning, is ignored.
type completionResponse struct {
	Choices []struct {
		Message struct {
			Content *string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// call posts body, a request for step, to {URL}/chat/completions and decodes
// the first choice's message content strictly into out: no unknown field, no
// trailing data.
func (c *Client) call(ctx context.Context, step string, body []byte, out any) (*exchange, *Error) {
	token := ""
	if c.TokenFile != "" {
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, fail(evidence.ClassUnreachable, "read token file: %v", err)
		}
		if token = strings.TrimSpace(string(b)); token == "" {
			return nil, fail(evidence.ClassUnreachable, "token file %s is empty", c.TokenFile)
		}
	}
	endpoint := strings.TrimSuffix(c.URL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fail(evidence.ClassUnreachable, "build request: %s", scrub(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
		if c.CAFile != "" {
			t, err := caTransport(c.CAFile)
			if err != nil {
				return nil, fail(evidence.ClassUnreachable, "%v", err)
			}
			client = &http.Client{Transport: t}
		}
	}
	hc := *client // never follow a redirect: the address is configuration only
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fail(transportClass(ctx, err), "%s", scrub(err))
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		if class := transportClass(ctx, err); class == evidence.ClassTimeout {
			return nil, fail(class, "read response: %s", scrub(err))
		}
		return nil, fail(evidence.ClassBadResponse, "read response: %s", scrub(err))
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		e := fail(evidence.ClassForbidden, "HTTP %s: %s", resp.Status, cut(raw))
		e.Status = resp.StatusCode
		return nil, e
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		e := fail(evidence.ClassBadResponse, "HTTP %s: %s", resp.Status, cut(raw))
		e.Status = resp.StatusCode
		return nil, e
	case len(raw) > maxBody:
		return nil, fail(evidence.ClassBadResponse, "response body is larger than %d bytes", maxBody)
	}

	var cr completionResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return nil, fail(evidence.ClassBadResponse, "decode response: %v", err)
	}
	if c.OnUsage != nil && cr.Usage != nil {
		c.OnUsage(step, cr.Usage.PromptTokens, cr.Usage.CompletionTokens)
	}
	if len(cr.Choices) == 0 {
		return nil, fail(evidence.ClassBadResponse, "the response has no choices")
	}
	ch := cr.Choices[0]
	if ch.FinishReason != "stop" {
		return nil, fail(evidence.ClassBadResponse, "finish_reason is %q, want stop", cut([]byte(ch.FinishReason)))
	}
	if ch.Message.Content == nil {
		return nil, fail(evidence.ClassBadResponse, "the message has no content")
	}
	content := *ch.Message.Content
	if len(content) > maxContent {
		return nil, fail(evidence.ClassBadResponse, "message content is larger than %d bytes", maxContent)
	}
	dec := json.NewDecoder(strings.NewReader(content))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return nil, fail(evidence.ClassBadResponse, "decode message content: %v: %s", err, cut([]byte(content)))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fail(evidence.ClassBadResponse, "message content has data after the answer: %s", cut([]byte(content)))
	}
	return &exchange{request: body, response: raw}, nil
}

// caTransports holds the transport built for each CA file path, so that
// calls share its connections. A file that could not be used is not kept: the
// next call reads it again.
var caTransports struct {
	sync.Mutex
	byPath map[string]*http.Transport
}

// caTransport returns the transport that also trusts the authorities in
// caFile, built once per path: a file that changes later is not read again.
func caTransport(caFile string) (*http.Transport, error) {
	caTransports.Lock()
	defer caTransports.Unlock()
	if t, ok := caTransports.byPath[caFile]; ok {
		return t, nil
	}
	t, err := tlsca.Transport(caFile)
	if err != nil {
		return nil, err
	}
	if caTransports.byPath == nil {
		caTransports.byPath = map[string]*http.Transport{}
	}
	caTransports.byPath[caFile] = t
	return t, nil
}

// transportClass maps a failed request to timeout (deadline, cancellation) or
// unreachable.
func transportClass(ctx context.Context, err error) string {
	var ne net.Error
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		(errors.As(err, &ne) && ne.Timeout()) {
		return evidence.ClassTimeout
	}
	return evidence.ClassUnreachable
}

// scrub is the text of a transport error without the server's address:
// *url.Error adds the URL, *net.OpError the dialled address and
// *net.DNSError the host name, so only their underlying cause is kept.
func scrub(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "lookup failed: " + dns.Err
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Op + ": " + op.Err.Error()
	}
	return err.Error()
}

// cut makes server text safe for a log line and bounds its length.
func cut(b []byte) string {
	s := strings.ToValidUTF8(string(b), "")
	if len(s) > maxDetail {
		s = strings.ToValidUTF8(s[:maxDetail], "") + "…"
	}
	return s
}
