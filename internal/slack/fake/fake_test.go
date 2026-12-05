package fake_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/internal/slack/fake"
)

const (
	token   = "xoxb-test-token"
	channel = "C0123456789"
)

var tsPattern = regexp.MustCompile(`^[0-9]{10}\.[0-9]{6}$`)

// answer is Slack's JSON answer.
type answer struct {
	OK               bool   `json:"ok"`
	Error            string `json:"error"`
	Channel          string `json:"channel"`
	TS               string `json:"ts"`
	ResponseMetadata struct {
		Messages []string `json:"messages"`
	} `json:"response_metadata"`
}

func start(t *testing.T) (*fake.Server, *httptest.Server) {
	t.Helper()
	f := fake.New(token, channel)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

// form sends a form-encoded request as slack-go does: the token in the
// "token" field when bearer is empty.
func form(t *testing.T, srv *httptest.Server, method string, v url.Values, bearer string) (*http.Response, answer) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/"+method, strings.NewReader(v.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return do(t, srv.Client(), req)
}

// jsonPost sends a JSON body with a bearer token.
func jsonPost(t *testing.T, srv *httptest.Server, method string, body any, bearer string) (*http.Response, answer) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/"+method, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return do(t, srv.Client(), req)
}

func do(t *testing.T, c *http.Client, req *http.Request) (*http.Response, answer) {
	t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var a answer
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			t.Fatalf("decode answer: %v", err)
		}
	}
	return resp, a
}

func header(text string) map[string]any {
	return map[string]any{"type": "header", "text": map[string]any{"type": "plain_text", "text": text}}
}

func section(text string) map[string]any {
	return map[string]any{"type": "section", "text": map[string]any{"type": "plain_text", "text": text}}
}

func blocksJSON(t *testing.T, blocks ...map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// postValues is a valid chat.postMessage form with the token in the body.
func postValues(t *testing.T, text string, blocks ...map[string]any) url.Values {
	v := url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "text": {text}}
	if blocks != nil {
		v.Set("blocks", blocksJSON(t, blocks...))
	}
	return v
}

// with returns a copy of v with key set to value.
func with(v url.Values, key, value string) url.Values {
	c := url.Values{}
	for k, vs := range v {
		c[k] = append([]string(nil), vs...)
	}
	c.Set(key, value)
	return c
}

// without returns a copy of v without key.
func without(v url.Values, key string) url.Values {
	c := with(v, key, "")
	c.Del(key)
	return c
}

func TestRejections(t *testing.T) {
	long := func(n int) string { return strings.Repeat("é", n) } // counted in characters, not bytes
	many := make([]map[string]any, 51)
	for i := range many {
		many[i] = section("x")
	}
	mrkdwn := map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "*b*"}}
	fieldMrkdwn := map[string]any{"type": "section", "fields": []any{map[string]any{"type": "mrkdwn", "text": "b"}}}
	contextAngle := map[string]any{"type": "context", "elements": []any{map[string]any{"type": "plain_text", "text": "a <b"}}}
	richText := map[string]any{"type": "rich_text", "elements": []any{}}

	cases := []struct {
		name   string
		values url.Values
		bearer string
		method string
		want   string
	}{
		{"missing token", url.Values{"channel": {channel}, "text": {"hi"}}, "", "chat.postMessage", "invalid_auth"},
		{"wrong token in form", url.Values{"token": {"xoxb-other"}, "channel": {channel}, "text": {"hi"}}, "", "chat.postMessage", "invalid_auth"},
		{"wrong bearer token", url.Values{"channel": {channel}, "text": {"hi"}}, "xoxb-other", "chat.postMessage", "invalid_auth"},
		{"another channel", url.Values{"token": {token}, "channel": {"C9999999999"}, "text": {"hi"}}, "", "chat.postMessage", "channel_not_found"},
		{"51 blocks", postValues(t, "hi", many...), "", "chat.postMessage", "invalid_blocks"},
		{"section of 3001", postValues(t, "hi", section(long(3001))), "", "chat.postMessage", "invalid_blocks"},
		{"header of 151", postValues(t, "hi", header(long(151))), "", "chat.postMessage", "invalid_blocks"},
		{"mrkdwn text", postValues(t, "hi", mrkdwn), "", "chat.postMessage", "invalid_blocks"},
		{"mrkdwn field", postValues(t, "hi", fieldMrkdwn), "", "chat.postMessage", "invalid_blocks"},
		{"< in a text object", postValues(t, "hi", section("<!channel>")), "", "chat.postMessage", "invalid_blocks"},
		{"< in a context element", postValues(t, "hi", contextAngle), "", "chat.postMessage", "invalid_blocks"},
		{"< in text", postValues(t, "<@U123> hi"), "", "chat.postMessage", "invalid_blocks"},
		{"a block that is not a text block", postValues(t, "hi", richText), "", "chat.postMessage", "invalid_blocks"},
		{"blocks that are not a list", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "text": {"hi"}, "blocks": {`{"type":"divider"}`}}, "", "chat.postMessage", "invalid_blocks"},
		{"update of an unknown ts", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "ts": {"1733400000.999900"}, "text": {"hi"}}, "", "chat.update", "message_not_found"},
		{"reply to an unknown ts", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "thread_ts": {"1733400000.999900"}, "text": {"hi"}}, "", "chat.postMessage", "message_not_found"},
		{"no text and no blocks", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}}, "", "chat.postMessage", "no_text"},
		{"no text and empty blocks", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "blocks": {"[]"}}, "", "chat.postMessage", "no_text"},
		{"a post without mrkdwn=false", without(postValues(t, "hi"), "mrkdwn"), "", "chat.postMessage", "invalid_arguments"},
		{"a post with mrkdwn=true", with(postValues(t, "hi"), "mrkdwn", "true"), "", "chat.postMessage", "invalid_arguments"},
		{"a reply without mrkdwn=false", url.Values{"token": {token}, "channel": {channel}, "thread_ts": {"1733400000.000100"}, "text": {"hi"}}, "", "chat.postMessage", "invalid_arguments"},
		{"an update without mrkdwn=false", url.Values{"token": {token}, "channel": {channel}, "ts": {"1733400000.000100"}, "text": {"hi"}}, "", "chat.update", "invalid_arguments"},
		{"a post with parse", with(postValues(t, "hi"), "parse", "none"), "", "chat.postMessage", "invalid_arguments"},
		{"a post with an empty parse", with(postValues(t, "hi"), "parse", ""), "", "chat.postMessage", "invalid_arguments"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, srv := start(t)
			resp, a := form(t, srv, c.method, c.values, c.bearer)
			if resp.StatusCode != http.StatusOK || a.OK || a.Error != c.want {
				t.Errorf("answer = %d %+v, want 200 ok:false %s", resp.StatusCode, a, c.want)
			}
			if n := len(f.Messages()); n != 0 {
				t.Errorf("the fake holds %d messages after a rejection", n)
			}
			if n := f.Calls(); n != 1 {
				t.Errorf("Calls() = %d, want 1", n)
			}
		})
	}
}

// TestInvalidBlocksReason: an invalid_blocks answer says why in
// response_metadata.messages, as Slack's does, naming the place with a JSON
// pointer.
func TestInvalidBlocksReason(t *testing.T) {
	many := make([]map[string]any, 51)
	for i := range many {
		many[i] = section("x")
	}
	cases := []struct {
		name   string
		values url.Values
		want   string
	}{
		{"51 blocks", postValues(t, "hi", many...), "[json-pointer:/blocks]"},
		{"section of 3001", postValues(t, "hi", header("h"), section(strings.Repeat("x", 3001))), "[json-pointer:/blocks/1/text]"},
		{"header of 151", postValues(t, "hi", header(strings.Repeat("x", 151))), "[json-pointer:/blocks/0/text]"},
		{"< in a block", postValues(t, "hi", section("ok"), section("<!channel>")), "[json-pointer:/blocks/1]"},
		{"< in text", postValues(t, "<@U123> hi"), "[json-pointer:/text]"},
		{"blocks that are not a list", with(postValues(t, "hi"), "blocks", `{"type":"divider"}`), "[json-pointer:/blocks]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, srv := start(t)
			_, a := form(t, srv, "chat.postMessage", c.values, "")
			msgs := a.ResponseMetadata.Messages
			if a.Error != "invalid_blocks" || len(msgs) != 1 || !strings.HasPrefix(msgs[0], "[ERROR] ") || !strings.HasSuffix(msgs[0], c.want) {
				t.Errorf("answer = %+v, want invalid_blocks with one message \"[ERROR] … %s\"", a, c.want)
			}
		})
	}
}

func TestLimitsAccepted(t *testing.T) {
	f, srv := start(t)
	blocks := make([]map[string]any, 50)
	blocks[0] = header(strings.Repeat("é", 150))
	blocks[1] = section(strings.Repeat("é", 3000))
	blocks[2] = map[string]any{"type": "context", "elements": []any{map[string]any{"type": "plain_text", "text": "‹!channel› &amp;"}}}
	blocks[3] = map[string]any{"type": "divider"}
	for i := 4; i < len(blocks); i++ {
		blocks[i] = section("x")
	}
	_, a := form(t, srv, "chat.postMessage", postValues(t, "Firing: a &amp; b", blocks...), "")
	if !a.OK || a.Channel != channel || !tsPattern.MatchString(a.TS) {
		t.Fatalf("answer = %+v", a)
	}
	if n := len(f.Messages()); n != 1 {
		t.Errorf("the fake holds %d messages", n)
	}
}

func TestRoundTrip(t *testing.T) {
	f, srv := start(t)
	first := blocksJSON(t, header("first"))
	_, a := form(t, srv, "chat.postMessage", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "text": {"one"}, "blocks": {first}}, "")
	if !a.OK {
		t.Fatalf("post: %+v", a)
	}
	ts := a.TS
	_, b := form(t, srv, "chat.postMessage", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "text": {"two"}}, "")
	if !b.OK || b.TS <= ts {
		t.Fatalf("second post: %+v, after %s", b, ts)
	}

	second := blocksJSON(t, header("edited"), section("body"))
	_, u := form(t, srv, "chat.update", url.Values{"token": {token}, "channel": {channel}, "mrkdwn": {"false"}, "ts": {ts}, "text": {"one, edited"}, "blocks": {second}}, "")
	if !u.OK || u.TS != ts {
		t.Fatalf("update: %+v", u)
	}
	_, r := jsonPost(t, srv, "chat.postMessage", map[string]any{"channel": channel, "thread_ts": ts, "text": "Resolved.", "mrkdwn": false}, token)
	if !r.OK || r.TS <= b.TS {
		t.Fatalf("reply: %+v", r)
	}

	msgs := f.Messages()
	if len(msgs) != 2 {
		t.Fatalf("Messages() = %+v, want 2 messages (a reply is not a message)", msgs)
	}
	m := msgs[0]
	if m.TS != ts || m.Text != "one, edited" || m.Edits != 1 || len(m.Replies) != 1 || m.Replies[0] != "Resolved." {
		t.Errorf("first message = %+v", m)
	}
	if !jsonEqual(t, m.Blocks, []byte(second)) {
		t.Errorf("blocks = %s, want %s", m.Blocks, second)
	}
	if msgs[1].TS != b.TS || msgs[1].Text != "two" || msgs[1].Edits != 0 || len(msgs[1].Replies) != 0 || msgs[1].Blocks != nil {
		t.Errorf("second message = %+v", msgs[1])
	}
	if n := f.Calls(); n != 4 {
		t.Errorf("Calls() = %d, want 4", n)
	}
}

func TestTimestamps(t *testing.T) {
	_, srv := start(t)
	var last string
	for i := range 12 {
		_, a := form(t, srv, "chat.postMessage", postValues(t, "m"+strconv.Itoa(i)), "")
		if !a.OK || !tsPattern.MatchString(a.TS) || a.TS <= last {
			t.Fatalf("post %d: ts %q after %q", i, a.TS, last)
		}
		last = a.TS
	}
	// Deterministic: a second fake issues the same first ts.
	_, other := start(t)
	_, a := form(t, other, "chat.postMessage", postValues(t, "m"), "")
	if a.TS != "1733400000.000100" {
		t.Errorf("first ts = %q, want 1733400000.000100", a.TS)
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	ra, _ := json.Marshal(x)
	rb, _ := json.Marshal(y)
	return bytes.Equal(ra, rb)
}

func TestFailNext(t *testing.T) {
	cases := []struct {
		kind       string
		status     int
		retryAfter string
		error      string
	}{
		{"429", http.StatusTooManyRequests, "1", ""},
		{"429:7", http.StatusTooManyRequests, "7", ""},
		{"500", http.StatusInternalServerError, "", ""},
		{"not_in_channel", http.StatusOK, "", "not_in_channel"},
		{"cant_update_message", http.StatusOK, "", "cant_update_message"},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			f, srv := start(t)
			f.FailNext(2, c.kind)
			for i := range 2 {
				resp, a := form(t, srv, "chat.postMessage", postValues(t, "hi"), "")
				if resp.StatusCode != c.status || resp.Header.Get("Retry-After") != c.retryAfter || a.OK || a.Error != c.error {
					t.Errorf("call %d: %d Retry-After %q %+v", i, resp.StatusCode, resp.Header.Get("Retry-After"), a)
				}
			}
			if n := len(f.Messages()); n != 0 {
				t.Errorf("a failed call stored %d messages", n)
			}
			if _, a := form(t, srv, "chat.postMessage", postValues(t, "hi"), ""); !a.OK {
				t.Errorf("third call: %+v", a)
			}
			if n := f.Calls(); n != 3 {
				t.Errorf("Calls() = %d, want 3", n)
			}
		})
	}
}

func TestFailNextHang(t *testing.T) {
	f, srv := start(t)
	f.FailNext(1, "hang")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/chat.postMessage", strings.NewReader(postValues(t, "hi").Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := srv.Client().Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("a hanging call answered %d", resp.StatusCode)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", err)
	}
	if _, a := form(t, srv, "chat.postMessage", postValues(t, "hi"), ""); !a.OK {
		t.Errorf("the call after the hang: %+v", a)
	}
	if n := len(f.Messages()); n != 1 {
		t.Errorf("the fake holds %d messages, want 1", n)
	}
}

func TestFailEvery(t *testing.T) {
	f, srv := start(t)
	f.FailNext(1, "500")
	f.FailEvery(3, "429")
	var got []int
	for range 7 {
		resp, _ := form(t, srv, "chat.postMessage", postValues(t, "hi"), "")
		got = append(got, resp.StatusCode)
	}
	// FailNext fails first; the calls it fails do not count towards every.
	want := []int{500, 200, 200, 429, 200, 200, 429}
	if !equalInts(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
	f.FailEvery(0, "")
	for range 3 {
		if resp, _ := form(t, srv, "chat.postMessage", postValues(t, "hi"), ""); resp.StatusCode != http.StatusOK {
			t.Errorf("after clearing: %d", resp.StatusCode)
		}
	}
	if n := len(f.Messages()); n != 7 {
		t.Errorf("the fake holds %d messages, want 7", n)
	}
	if n := f.Calls(); n != 10 {
		t.Errorf("Calls() = %d, want 10", n)
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFailKinds(t *testing.T) {
	for _, k := range []string{"429", "429:0", "429:30", "500", "hang", "invalid_auth", "ratelimited"} {
		if !fake.ValidKind(k) {
			t.Errorf("ValidKind(%q) = false", k)
		}
	}
	for _, k := range []string{"", "404", "429:", "429:x", "429:-1", "Invalid", "a b", "<x>"} {
		if fake.ValidKind(k) {
			t.Errorf("ValidKind(%q) = true", k)
		}
	}
}

func TestHTTPControl(t *testing.T) {
	f, srv := start(t)
	c := srv.Client()
	ctl := func(query string) int {
		resp, err := c.Post(srv.URL+"/fail?"+query, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, bad := range []string{"kind=429", "n=1", "n=1&kind=404", "n=-1&kind=500", "n=1&every=2&kind=500", "n=x&kind=500"} {
		if code := ctl(bad); code != http.StatusBadRequest {
			t.Errorf("POST /fail?%s = %d, want 400", bad, code)
		}
	}
	if code := ctl("n=1&kind=is_archived"); code != http.StatusNoContent {
		t.Fatalf("POST /fail?n=1 = %d", code)
	}
	if _, a := form(t, srv, "chat.postMessage", postValues(t, "hi"), ""); a.Error != "is_archived" {
		t.Errorf("after /fail?n=1: %+v", a)
	}
	if code := ctl("every=2&kind=500"); code != http.StatusNoContent {
		t.Fatalf("POST /fail?every=2 = %d", code)
	}
	var statuses []int
	for range 4 {
		resp, _ := form(t, srv, "chat.postMessage", postValues(t, "hi"), "")
		statuses = append(statuses, resp.StatusCode)
	}
	if want := []int{200, 500, 200, 500}; !equalInts(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}
	if code := ctl("every=0&kind=500"); code != http.StatusNoContent {
		t.Fatalf("clearing = %d", code)
	}
	if code := ctl("n=0&kind=500"); code != http.StatusNoContent {
		t.Fatalf("clearing = %d", code)
	}

	resp, err := c.Get(srv.URL + "/messages")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var got struct {
		Calls    int            `json:"calls"`
		Messages []fake.Message `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Calls != 5 || got.Calls != f.Calls() || len(got.Messages) != 2 {
		t.Errorf("GET /messages = %+v", got)
	}
	for i, m := range f.Messages() {
		if got.Messages[i].TS != m.TS || got.Messages[i].Text != m.Text {
			t.Errorf("message %d = %+v, want %+v", i, got.Messages[i], m)
		}
	}

	for _, path := range []string{"/chat.delete", "/messages/x"} {
		resp, err := c.Post(srv.URL+path, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", path, resp.StatusCode)
		}
	}
	if n := f.Calls(); n != 5 {
		t.Errorf("control requests were counted: Calls() = %d", n)
	}
}

// TestGoldensAccepted posts every golden message of the renderer, as a JSON
// body with a bearer token: the fake accepts what the renderer makes.
func TestGoldensAccepted(t *testing.T) {
	files, err := filepath.Glob("../testdata/messages/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden messages: %v", err)
	}
	f, srv := start(t)
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Text   string          `json:"text"`
			Blocks json.RawMessage `json:"blocks"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		body := map[string]any{"channel": channel, "text": m.Text, "blocks": m.Blocks, "unfurl_links": false, "unfurl_media": false, "mrkdwn": false}
		if _, a := jsonPost(t, srv, "chat.postMessage", body, token); !a.OK {
			t.Errorf("%s: %+v", filepath.Base(file), a)
		}
	}
	if n := len(f.Messages()); n != len(files) {
		t.Errorf("the fake holds %d messages, want %d", n, len(files))
	}
}

// TestJSONBodyNeedsMrkdwnFalse: a JSON body is held to the same rule as a
// form: the text is sent with formatting off, and no parse mode.
func TestJSONBodyNeedsMrkdwnFalse(t *testing.T) {
	f, srv := start(t)
	for name, body := range map[string]map[string]any{
		"no mrkdwn":   {"channel": channel, "text": "hi"},
		"mrkdwn true": {"channel": channel, "text": "hi", "mrkdwn": true},
		"parse":       {"channel": channel, "text": "hi", "mrkdwn": false, "parse": "none"},
	} {
		if _, a := jsonPost(t, srv, "chat.postMessage", body, token); a.OK || a.Error != "invalid_arguments" {
			t.Errorf("%s: %+v, want invalid_arguments", name, a)
		}
	}
	if _, a := jsonPost(t, srv, "chat.postMessage", map[string]any{"channel": channel, "text": "hi", "mrkdwn": false}, token); !a.OK {
		t.Errorf("mrkdwn false: %+v", a)
	}
	if n := len(f.Messages()); n != 1 {
		t.Errorf("the fake holds %d messages, want 1", n)
	}
}

func TestJSONBodyNeedsBearer(t *testing.T) {
	_, srv := start(t)
	body := map[string]any{"channel": channel, "text": "hi", "token": token}
	if _, a := jsonPost(t, srv, "chat.postMessage", body, ""); a.Error != "invalid_auth" {
		t.Errorf("a JSON body with a token field and no bearer: %+v", a)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/chat.postMessage", strings.NewReader("{"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if _, a := do(t, srv.Client(), req); a.OK || a.Error != "invalid_json" {
		t.Errorf("a malformed JSON body: %+v", a)
	}
}
