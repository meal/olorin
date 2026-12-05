package slack

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	slackapi "github.com/slack-go/slack"

	"github.com/meal/olorin/internal/slack/fake"
)

const (
	testToken   = "xoxb-1234-secret-token"
	testChannel = "C0123456789"
)

func tokenFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// startFake serves a fake over httptest and returns it with a client of it.
func startFake(t *testing.T) (*fake.Server, *httptest.Server, *Client) {
	t.Helper()
	f := fake.New(testToken, testChannel)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv, &Client{APIURL: srv.URL, TokenFile: tokenFile(t, testToken+"\n"), HTTP: srv.Client()}
}

func testMessage(headline string) Message {
	return Message{
		Text: "🔴 Firing: " + headline + " &amp; more",
		Blocks: []slackapi.Block{
			slackapi.NewHeaderBlock(plain("🔴 Firing · " + headline)),
			section("Impact: ‹!channel› waits."),
		},
	}
}

func TestClientPostUpdateReply(t *testing.T) {
	f, _, c := startFake(t)
	ctx := context.Background()
	ts, err := c.Post(ctx, testChannel, testMessage("first"))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	if ts != "1733400000.000100" {
		t.Errorf("ts = %q", ts)
	}
	if err := c.Update(ctx, testChannel, ts, testMessage("edited")); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := c.Reply(ctx, testChannel, ts, "Resolved at 10:05 UTC & <done>."); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	msgs := f.Messages()
	if len(msgs) != 1 {
		t.Fatalf("the fake holds %d messages", len(msgs))
	}
	m := msgs[0]
	if m.TS != ts || m.Text != "🔴 Firing: edited &amp; more" || m.Edits != 1 || !strings.Contains(string(m.Blocks), "🔴 Firing · edited") {
		t.Errorf("message = %+v", m)
	}
	if len(m.Replies) != 1 || m.Replies[0] != "Resolved at 10:05 UTC &amp; ‹done›." {
		t.Errorf("replies = %q", m.Replies)
	}
	if n := f.Calls(); n != 3 {
		t.Errorf("Calls() = %d, want 3", n)
	}
}

// constructed serves fixed answers that the fake, being a compliant server,
// does not give.
func constructed(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{APIURL: srv.URL + "/", TokenFile: tokenFile(t, testToken), HTTP: srv.Client()}
}

func TestClientErrorClasses(t *testing.T) {
	type call func(context.Context, *Client) error
	post := func(ctx context.Context, c *Client) error {
		_, err := c.Post(ctx, testChannel, testMessage("x"))
		return err
	}
	postTo := func(ch string) call {
		return func(ctx context.Context, c *Client) error { _, err := c.Post(ctx, ch, testMessage("x")); return err }
	}
	update := func(ctx context.Context, c *Client) error {
		return c.Update(ctx, testChannel, "1733400000.999900", testMessage("x"))
	}
	reply := func(ctx context.Context, c *Client) error {
		return c.Reply(ctx, testChannel, "1733400000.999900", "Resolved.")
	}
	failNext := func(kind string) func(*testing.T, *fake.Server, *Client) {
		return func(_ *testing.T, f *fake.Server, _ *Client) { f.FailNext(1, kind) }
	}
	tokenIs := func(content string) func(*testing.T, *fake.Server, *Client) {
		return func(t *testing.T, _ *fake.Server, c *Client) { c.TokenFile = tokenFile(t, content) }
	}
	slackError := func(name string) func(*testing.T, *fake.Server, *Client) { return failNext(name) }

	cases := []struct {
		name       string
		setup      func(*testing.T, *fake.Server, *Client)
		call       call
		class      string
		retryAfter time.Duration
		gone       bool
	}{
		{"connection refused", func(t *testing.T, _ *fake.Server, c *Client) {
			closed := httptest.NewServer(http.NotFoundHandler())
			closed.Close()
			c.APIURL = closed.URL
		}, post, ClassUnreachable, 0, false},
		{"500", failNext("500"), post, ClassUnreachable, 0, false},
		{"hang past the deadline", failNext("hang"), post, ClassTimeout, 0, false},
		{"429", failNext("429:7"), post, ClassRateLimited, 7 * time.Second, false},
		{"wrong token", tokenIs("xoxb-other"), post, ClassAuth, 0, false},
		{"invalid_auth", slackError("invalid_auth"), post, ClassAuth, 0, false},
		{"not_authed", slackError("not_authed"), post, ClassAuth, 0, false},
		{"token_revoked", slackError("token_revoked"), post, ClassAuth, 0, false},
		{"token_expired", slackError("token_expired"), post, ClassAuth, 0, false},
		{"account_inactive", slackError("account_inactive"), post, ClassAuth, 0, false},
		{"missing_scope", slackError("missing_scope"), post, ClassAuth, 0, false},
		{"unreadable token file", func(t *testing.T, _ *fake.Server, c *Client) {
			c.TokenFile = filepath.Join(t.TempDir(), "missing")
		}, post, ClassAuth, 0, false},
		{"empty token file", tokenIs(" \n"), post, ClassAuth, 0, false},
		{"another channel", nil, postTo("C9999999999"), ClassChannel, 0, false},
		{"not_in_channel", slackError("not_in_channel"), post, ClassChannel, 0, false},
		{"is_archived", slackError("is_archived"), post, ClassChannel, 0, false},
		{"update of an unknown ts", nil, update, ClassRejected, 0, true},
		{"reply to an unknown ts", nil, reply, ClassRejected, 0, true},
		{"cant_update_message", slackError("cant_update_message"), post, ClassRejected, 0, true},
		{"invalid_blocks", nil, func(ctx context.Context, c *Client) error {
			_, err := c.Post(ctx, testChannel, Message{Text: "x", Blocks: []slackapi.Block{section("<!channel>")}})
			return err
		}, ClassRejected, 0, false},
		{"another ok:false", slackError("msg_too_long"), post, ClassRejected, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _, c := startFake(t)
			if tc.setup != nil {
				tc.setup(t, f, c)
			}
			// The caller's 10 s timeout, shortened for the test.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if tc.class == ClassTimeout {
				ctx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancel()
			}
			err := tc.call(ctx, c)
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("err = %v (%T), want *Error", err, err)
			}
			if e.Class != tc.class || e.RetryAfter != tc.retryAfter {
				t.Errorf("err = %+v, want class %s, RetryAfter %s", e, tc.class, tc.retryAfter)
			}
			if Gone(err) != tc.gone {
				t.Errorf("Gone = %v, want %v", Gone(err), tc.gone)
			}
			checkDetail(t, e)
		})
	}
}

func checkDetail(t *testing.T, e *Error) {
	t.Helper()
	if e.Detail == "" || len([]rune(e.Detail)) > 200 {
		t.Errorf("Detail has %d characters", len([]rune(e.Detail)))
	}
	if strings.Contains(e.Detail, testToken) || strings.Contains(e.Error(), testToken) {
		t.Error("the error holds the token") // not printed: it would print the token
	}
}

func TestClientConstructedAnswers(t *testing.T) {
	cases := []struct {
		name       string
		handler    http.HandlerFunc
		class      string
		retryAfter time.Duration
	}{
		{"429 without Retry-After", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}, ClassRateLimited, 0},
		{"ok:false without an error name", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ok":false}`)
		}, ClassRejected, 0},
		{"ok:true without a ts", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ok":true,"channel":"C0123456789"}`)
		}, ClassRejected, 0},
		{"a body that is not JSON", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `<html>proxy</html>`)
		}, ClassUnreachable, 0},
		{"404", http.NotFound, ClassUnreachable, 0},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere"+r.URL.Path, http.StatusTemporaryRedirect)
		}, ClassUnreachable, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := constructed(t, tc.handler)
			_, err := c.Post(context.Background(), testChannel, testMessage("x"))
			var e *Error
			if !errors.As(err, &e) || e.Class != tc.class || e.RetryAfter != tc.retryAfter {
				t.Fatalf("err = %v, want class %s", err, tc.class)
			}
			checkDetail(t, e)
		})
	}
}

func TestClientFollowsNoRedirect(t *testing.T) {
	f, target, _ := startFake(t)
	redirector := constructed(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	redirector.HTTP = &http.Client{} // the caller's client follows redirects; Client must not
	if _, err := redirector.Post(context.Background(), testChannel, testMessage("x")); err == nil {
		t.Fatal("a redirect was followed")
	}
	if n := f.Calls(); n != 0 {
		t.Errorf("the redirect's target received %d calls", n)
	}
	if redirector.HTTP.CheckRedirect != nil {
		t.Error("the caller's http.Client was changed")
	}
}

func TestClientRereadsToken(t *testing.T) {
	f, _, c := startFake(t)
	if err := os.WriteFile(c.TokenFile, []byte("xoxb-old"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := c.Post(context.Background(), testChannel, testMessage("x"))
	var e *Error
	if !errors.As(err, &e) || e.Class != ClassAuth {
		t.Fatalf("with the old token: %v", err)
	}
	if err := os.WriteFile(c.TokenFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post(context.Background(), testChannel, testMessage("x")); err != nil {
		t.Fatalf("after the token file changed: %v", err)
	}
	if n := len(f.Messages()); n != 1 {
		t.Errorf("the fake holds %d messages", n)
	}
}

func TestClientSendsNoUnfurl(t *testing.T) {
	f := fake.New(testToken, testChannel)
	var (
		mu       sync.Mutex
		received []url.Values
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		v, err := url.ParseQuery(string(body))
		if err != nil {
			t.Errorf("body is not a form: %v", err)
		}
		mu.Lock()
		received = append(received, v)
		mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := &Client{APIURL: srv.URL, TokenFile: tokenFile(t, testToken), HTTP: srv.Client()}
	ctx := context.Background()
	ts, err := c.Post(ctx, testChannel, testMessage("x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, testChannel, ts, testMessage("y")); err != nil {
		t.Fatal(err)
	}
	if err := c.Reply(ctx, testChannel, ts, "Resolved."); err != nil {
		t.Fatal(err)
	}
	if len(received) != 3 {
		t.Fatalf("received %d calls", len(received))
	}
	for i, v := range received {
		if v.Get("unfurl_links") != "false" || v.Get("unfurl_media") != "false" {
			t.Errorf("call %d: unfurl_links=%q unfurl_media=%q", i, v.Get("unfurl_links"), v.Get("unfurl_media"))
		}
		if v.Has("reply_broadcast") {
			t.Errorf("call %d sends reply_broadcast", i)
		}
		// The notification text is shown as sent: no formatting, no links.
		if v.Get("mrkdwn") != "false" || v.Has("parse") {
			t.Errorf("call %d: mrkdwn=%q, parse sent %v; want mrkdwn=false and no parse", i, v.Get("mrkdwn"), v.Has("parse"))
		}
	}
	if r := received[2]; r.Get("thread_ts") != ts || !strings.Contains(r.Get("blocks"), `"type":"plain_text"`) {
		t.Errorf("the reply sent thread_ts %q and blocks %s", r.Get("thread_ts"), r.Get("blocks"))
	}
}

func TestClientLogsNoToken(t *testing.T) {
	// Constructed: a server that echoes the token in its error name and in
	// its status line.
	for name, h := range map[string]http.HandlerFunc{
		"error name": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ok":false,"error":"bad token `+testToken+`"}`)
		},
		"response metadata": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_blocks","response_metadata":{"messages":["bad token `+testToken+`"]}}`)
		},
		"status": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Token", testToken)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, testToken)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := constructed(t, h)
			_, err := c.Post(context.Background(), testChannel, testMessage("x"))
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("err = %v", err)
			}
			checkDetail(t, e)
		})
	}
	// A token in the request URL's place: the address is in a transport
	// error's text.
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	c := &Client{APIURL: closed.URL + "/" + testToken, TokenFile: tokenFile(t, testToken)}
	_, err := c.Post(context.Background(), testChannel, testMessage("x"))
	var e *Error
	if !errors.As(err, &e) || e.Class != ClassUnreachable {
		t.Fatalf("err = %v", err)
	}
	checkDetail(t, e)
}

// TestClientDetailHasReason: Slack's reason for refusing a message, in
// response_metadata.messages, is in the error's detail after its name.
func TestClientDetailHasReason(t *testing.T) {
	_, _, c := startFake(t)
	_, err := c.Post(context.Background(), testChannel, Message{Text: "x", Blocks: []slackapi.Block{section("<!channel>")}})
	var e *Error
	if !errors.As(err, &e) || e.Class != ClassRejected {
		t.Fatalf("err = %v", err)
	}
	if !strings.HasPrefix(e.Detail, "invalid_blocks: [ERROR] ") || !strings.Contains(e.Detail, "[json-pointer:/blocks/0]") {
		t.Errorf("Detail = %q, want invalid_blocks and the fake's reason", e.Detail)
	}
	checkDetail(t, e)

	// Constructed: several messages, together over the limit and holding
	// a control character.
	c = constructed(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_blocks","response_metadata":{"messages":["[ERROR] one\u0007","`+strings.Repeat("é", 300)+`"]}}`)
	})
	_, err = c.Post(context.Background(), testChannel, testMessage("x"))
	if !errors.As(err, &e) || e.Class != ClassRejected {
		t.Fatalf("err = %v", err)
	}
	n := len([]rune(e.Detail))
	if n != 200 || !strings.HasPrefix(e.Detail, "invalid_blocks: [ERROR] one") || !strings.Contains(e.Detail, "; éé") || strings.Contains(e.Detail, "\a") {
		t.Errorf("Detail has %d characters: %q", n, e.Detail)
	}
}

func TestClientDetailCut(t *testing.T) {
	c := constructed(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":false,"error":"`+strings.Repeat("é", 300)+`\u0007"}`)
	})
	_, err := c.Post(context.Background(), testChannel, testMessage("x"))
	var e *Error
	if !errors.As(err, &e) || e.Class != ClassRejected {
		t.Fatalf("err = %v", err)
	}
	if n := len([]rune(e.Detail)); n != 200 || strings.Contains(e.Detail, "\a") {
		t.Errorf("Detail has %d characters: %q", n, e.Detail)
	}
}
