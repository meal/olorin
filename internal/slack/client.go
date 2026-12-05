package slack

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	slackapi "github.com/slack-go/slack"

	"github.com/meal/olorin/internal/collect/kube"
)

// Error classes, from the delivery's point of view.
const (
	ClassUnreachable = "unreachable"
	ClassTimeout     = "timeout"
	ClassRateLimited = "rate_limited"
	ClassAuth        = "auth"
	ClassChannel     = "channel"
	ClassRejected    = "rejected"
)

// maxDetail is the length, in characters, an error's detail is cut to.
const maxDetail = 200

// Error is a failed Slack call.
type Error struct {
	Class string
	// Detail is Slack's error name, with the reasons of its
	// response_metadata.messages if any, or the transport's error;
	// printable and at most 200 characters. It is meant for the log and
	// never holds the token.
	Detail string
	// RetryAfter is Slack's Retry-After for ClassRateLimited, else 0.
	RetryAfter time.Duration

	name string // Slack's error name for an ok: false answer
}

func (e *Error) Error() string { return "slack: " + e.Class + ": " + e.Detail }

// Gone reports whether err says the message no longer exists or can no
// longer be edited (someone deleted it): message_not_found or
// cant_update_message.
func Gone(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.name == "message_not_found" || e.name == "cant_update_message")
}

// Client calls Slack's Web API as a bot. It adds no retry; each call is
// bounded by its context.
type Client struct {
	// APIURL is the Web API's base, e.g. https://slack.com/api.
	APIURL string
	// TokenFile holds the bot token. It is read on every call, so a rotated
	// token is used without a restart.
	TokenFile string
	// HTTP is the HTTP client (http.DefaultClient's settings if nil). It is
	// copied; redirects are never followed.
	HTTP *http.Client
}

// Post posts m to channel and returns the message's ts.
func (c *Client) Post(ctx context.Context, channel string, m Message) (string, error) {
	return c.send(ctx, channel, slackapi.MsgOptionPost(), content(m))
}

// Update replaces the text and blocks of the message ts in channel with m's.
func (c *Client) Update(ctx context.Context, channel, ts string, m Message) error {
	_, err := c.send(ctx, channel, slackapi.MsgOptionUpdate(ts), content(m))
	return err
}

// Reply posts text in the thread of the message ts, as a plain_text section,
// without sending it to the channel as well.
func (c *Client) Reply(ctx context.Context, channel, ts, text string) error {
	text = Clean(text)
	m := Message{
		Text:   strings.ReplaceAll(text, "&", "&amp;"),
		Blocks: []slackapi.Block{section(text)},
	}
	_, err := c.send(ctx, channel, slackapi.MsgOptionPost(), slackapi.MsgOptionTS(ts), content(m))
	return err
}

// content is m's text and blocks, with formatting of the text off
// (mrkdwn=false: no bold, no links) and link and media unfurling off. The
// text is sent as it is: Render has escaped it.
func content(m Message) slackapi.MsgOption {
	return slackapi.MsgOptionCompose(
		slackapi.MsgOptionText(m.Text, false),
		slackapi.MsgOptionBlocks(m.Blocks...),
		slackapi.MsgOptionDisableMarkdown(),
		slackapi.MsgOptionDisableLinkUnfurl(),
		slackapi.MsgOptionDisableMediaUnfurl(),
	)
}

// send makes one call and returns the message's ts.
func (c *Client) send(ctx context.Context, channel string, opts ...slackapi.MsgOption) (string, error) {
	b, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", &Error{Class: ClassAuth, Detail: detail("read token file: "+err.Error(), "")}
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", &Error{Class: ClassAuth, Detail: detail("token file "+c.TokenFile+" is empty", "")}
	}
	api := slackapi.New(token,
		slackapi.OptionAPIURL(strings.TrimSuffix(c.APIURL, "/")+"/"),
		slackapi.OptionHTTPClient(c.httpClient()))
	_, ts, _, err := api.SendMessageContext(ctx, channel, opts...)
	if err != nil {
		return "", classify(err, token)
	}
	if ts == "" {
		// slack-go reports no error for ok: false without an error name.
		return "", &Error{Class: ClassRejected, Detail: "Slack answered without a message ts"}
	}
	return ts, nil
}

func (c *Client) httpClient() *http.Client {
	h := http.Client{}
	if c.HTTP != nil {
		h = *c.HTTP
	}
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &h
}

// classify maps an error from slack-go to an Error.
func classify(err error, token string) *Error {
	var (
		limited *slackapi.RateLimitedError
		status  slackapi.StatusCodeError
		answer  slackapi.SlackErrorResponse
		netErr  net.Error
	)
	switch {
	case errors.As(err, &limited):
		return &Error{Class: ClassRateLimited, Detail: detail(err.Error(), token), RetryAfter: limited.RetryAfter}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return &Error{Class: ClassTimeout, Detail: detail(err.Error(), token)}
	case errors.As(err, &status):
		if status.Code == http.StatusTooManyRequests { // without Retry-After
			return &Error{Class: ClassRateLimited, Detail: detail(err.Error(), token)}
		}
		// 5xx, and any other status: a redirect or a 404 is no Slack API.
		return &Error{Class: ClassUnreachable, Detail: detail(err.Error(), token)}
	case errors.As(err, &answer):
		// Slack's reason, if any, follows the error name: for invalid_blocks
		// it names the block at fault.
		text := answer.Err
		if msgs := answer.ResponseMetadata.Messages; len(msgs) > 0 {
			text += ": " + strings.Join(msgs, "; ")
		}
		return &Error{Class: answerClass(answer.Err), Detail: detail(text, token), name: answer.Err}
	}
	// No connection, or an answer that is not Slack's JSON.
	return &Error{Class: ClassUnreachable, Detail: detail(err.Error(), token)}
}

// answerClass is the class of Slack's ok: false error name.
func answerClass(name string) string {
	switch name {
	case "invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive", "missing_scope":
		return ClassAuth
	case "channel_not_found", "not_in_channel", "is_archived":
		return ClassChannel
	}
	return ClassRejected
}

// detail makes s fit for the log: the token removed, printable, and cut.
func detail(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[token]")
	}
	return cut(kube.Printable(s), maxDetail, "…")
}
