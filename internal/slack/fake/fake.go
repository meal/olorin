// Package fake is a strict stand-in for the two methods of Slack's Web API
// that olorin calls, chat.postMessage and chat.update, for tests and the
// demo. It accepts what Slack accepts for one bot token and one channel, and
// rejects, with Slack's error names, what Slack's documentation says Slack
// rejects. It is stricter than Slack on two points on purpose: any "<" in a
// text object or in the fallback text is rejected, so that an unescaped
// mention, link or command fails a test; and a call that does not send
// mrkdwn=false, or sends parse, is rejected with invalid_arguments, so that
// a fallback text Slack would format or link fails a test.
//
// Requests may be form-encoded, as slack-go sends them (the token in the
// "token" field or an Authorization header, blocks as a JSON string), or a
// JSON body with an "Authorization: Bearer" header.
//
// Besides the API it serves GET /messages, the messages it holds and the
// number of API calls, and POST /fail?n=&kind= and POST /fail?every=&kind=,
// which make calls fail (see FailNext and FailEvery).
package fake

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// Slack's limits.
const (
	maxBlocks  = 50
	maxSection = 3000
	maxHeader  = 150
	maxBody    = 1 << 20
)

// baseTime is the second of the first ts issued: 2024-12-05T12:00:00Z.
const baseTime = 1733400000

// Message is a message the fake holds.
type Message struct {
	TS   string `json:"ts"`
	Text string `json:"text"`
	// Blocks is the blocks as last sent; nil when the message has none.
	Blocks json.RawMessage `json:"blocks"`
	// Edits counts the chat.update calls of the message the fake accepted.
	Edits int `json:"edits"`
	// Replies is the text of each reply in the message's thread, in order.
	Replies []string `json:"replies"`
}

// Server is the fake. Its zero value is not usable; call New.
type Server struct {
	token, channel string
	mux            *http.ServeMux

	mu        sync.Mutex
	messages  []*Message
	byTS      map[string]*Message
	issued    int // ts values issued, messages and replies
	calls     int
	nextN     int
	nextKind  string
	every     int
	everyKind string
	everySeen int // calls counted towards every since FailEvery
}

// New returns a fake that accepts the bot token and posts only to channel.
func New(token, channel string) *Server {
	s := &Server{token: token, channel: channel, byTS: map[string]*Message{}}
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("POST /chat.postMessage", s.api)
	s.mux.HandleFunc("POST /chat.update", s.api)
	s.mux.HandleFunc("GET /messages", s.serveMessages)
	s.mux.HandleFunc("POST /fail", s.serveFail)
	return s
}

// ServeHTTP serves the API and the control endpoints.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// Messages returns a copy of the messages the fake holds, in the order they
// were posted. Replies are not messages; they are listed on their parent.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.messages))
	for i, m := range s.messages {
		out[i] = *m
		out[i].Blocks = append(json.RawMessage(nil), m.Blocks...)
		out[i].Replies = append([]string{}, m.Replies...)
	}
	return out
}

// Calls returns the number of API calls received, failed ones included.
func (s *Server) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

var (
	errorName = regexp.MustCompile(`^[a-z][a-z_]*$`)
	retryKind = regexp.MustCompile(`^429:([0-9]{1,4})$`)
)

// ValidKind reports whether kind names a failure: "429" (HTTP 429 with
// Retry-After: 1), "429:N" (with Retry-After: N seconds), "500" (HTTP 500
// with an HTML body), "hang" (no answer until the client gives up), or a
// Slack error name such as "invalid_auth" (HTTP 200 with ok: false).
func ValidKind(kind string) bool {
	return kind == "429" || kind == "500" || kind == "hang" || retryKind.MatchString(kind) || errorName.MatchString(kind)
}

// FailNext makes the next n API calls fail with kind (see ValidKind); n = 0
// clears it. It takes precedence over FailEvery, and the calls it fails do
// not count towards FailEvery. It panics on an invalid kind.
func (s *Server) FailNext(n int, kind string) {
	mustKind(n, kind)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextN, s.nextKind = n, kind
}

// FailEvery makes every nth API call from now on fail with kind (see
// ValidKind) until it is cleared with n = 0. It panics on an invalid kind.
func (s *Server) FailEvery(n int, kind string) {
	mustKind(n, kind)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.every, s.everyKind, s.everySeen = n, kind, 0
}

func mustKind(n int, kind string) {
	if n < 0 || (n > 0 && !ValidKind(kind)) {
		panic(fmt.Sprintf("fake: invalid failure %d × %q", n, kind))
	}
}

// request is an API call's arguments, from a form or a JSON body.
type request struct {
	token, channel, text, ts, threadTS string
	blocks                             json.RawMessage
	// plain is true when the call sends mrkdwn=false and no parse.
	plain bool
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	req, bad := parse(w, r)

	s.mu.Lock()
	s.calls++
	kind := s.failure()
	s.mu.Unlock()
	if kind != "" {
		fail(w, r, kind)
		return
	}
	if bad != "" {
		slackError(w, bad)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if req.token != s.token {
		slackError(w, "invalid_auth")
		return
	}
	if req.channel != s.channel {
		slackError(w, "channel_not_found")
		return
	}
	if !req.plain {
		slackError(w, "invalid_arguments")
		return
	}
	if req.text == "" && (len(req.blocks) == 0 || isEmptyList(req.blocks)) {
		slackError(w, "no_text")
		return
	}
	reason := ""
	if strings.Contains(req.text, "<") {
		reason = `"<" is refused in text [json-pointer:/text]`
	} else if req.blocks != nil {
		reason = blocksProblem(req.blocks)
	}
	if reason != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "invalid_blocks",
			"response_metadata": map[string]any{"messages": []string{"[ERROR] " + reason}}})
		return
	}
	switch {
	case method == "chat.update":
		m := s.byTS[req.ts]
		if m == nil {
			slackError(w, "message_not_found")
			return
		}
		m.Text, m.Blocks = req.text, req.blocks
		m.Edits++
		ok(w, map[string]any{"channel": s.channel, "ts": m.TS, "text": m.Text})
	case req.threadTS != "":
		parent := s.byTS[req.threadTS]
		if parent == nil {
			slackError(w, "message_not_found")
			return
		}
		parent.Replies = append(parent.Replies, req.text)
		ok(w, map[string]any{"channel": s.channel, "ts": s.nextTS(), "message": map[string]any{"text": req.text, "thread_ts": parent.TS}})
	default:
		m := &Message{TS: s.nextTS(), Text: req.text, Blocks: req.blocks, Replies: []string{}}
		s.messages = append(s.messages, m)
		s.byTS[m.TS] = m
		ok(w, map[string]any{"channel": s.channel, "ts": m.TS, "message": map[string]any{"text": m.Text}})
	}
}

// failure returns the kind the current call fails with, or "". s.mu is held.
func (s *Server) failure() string {
	if s.nextN > 0 {
		s.nextN--
		return s.nextKind
	}
	if s.every > 0 {
		s.everySeen++
		if s.everySeen%s.every == 0 {
			return s.everyKind
		}
	}
	return ""
}

// nextTS issues a ts in Slack's format, 100 µs after the last. s.mu is held.
func (s *Server) nextTS() string {
	s.issued++
	micros := s.issued * 100
	return fmt.Sprintf("%d.%06d", baseTime+micros/1_000_000, micros%1_000_000)
}

// parse reads a call's arguments. bad is the Slack error for a body that
// cannot be read.
func parse(w http.ResponseWriter, r *http.Request) (req request, bad string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	bearer, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/json" {
		var body struct {
			Channel  string          `json:"channel"`
			Text     string          `json:"text"`
			TS       string          `json:"ts"`
			ThreadTS string          `json:"thread_ts"`
			Blocks   json.RawMessage `json:"blocks"`
			Mrkdwn   *bool           `json:"mrkdwn"`
			Parse    *string         `json:"parse"`
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(raw, &body) != nil {
			return request{}, "invalid_json"
		}
		// A JSON body is authorised only by its header.
		req = request{channel: body.Channel, text: body.Text, ts: body.TS, threadTS: body.ThreadTS, blocks: body.Blocks,
			plain: body.Mrkdwn != nil && !*body.Mrkdwn && body.Parse == nil}
		if hasBearer {
			req.token = bearer
		}
		if string(req.blocks) == "null" {
			req.blocks = nil
		}
		return req, ""
	}
	if err := r.ParseForm(); err != nil {
		return request{}, "invalid_form_data"
	}
	f := r.PostForm
	req = request{token: f.Get("token"), channel: f.Get("channel"), text: f.Get("text"), ts: f.Get("ts"), threadTS: f.Get("thread_ts"),
		plain: f.Get("mrkdwn") == "false" && !f.Has("parse")}
	if hasBearer {
		req.token = bearer
	}
	if f.Has("blocks") {
		req.blocks = json.RawMessage(f.Get("blocks"))
	}
	return req, ""
}

func isEmptyList(raw json.RawMessage) bool {
	var l []json.RawMessage
	return json.Unmarshal(raw, &l) == nil && len(l) == 0
}

// blocksProblem checks blocks against Slack's limits and the fake's rule
// that every text is plain_text without "<", and returns what is wrong, as
// Slack words it in response_metadata.messages (the place as a JSON
// pointer), or "". Only the block types that carry text in text objects,
// and dividers, are accepted.
func blocksProblem(raw json.RawMessage) string {
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return "must be a list of block objects [json-pointer:/blocks]"
	}
	if len(blocks) > maxBlocks {
		return fmt.Sprintf("no more than %d items allowed [json-pointer:/blocks]", maxBlocks)
	}
	for i, b := range blocks {
		at := fmt.Sprintf("/blocks/%d", i)
		if b == nil {
			return "must be an object [json-pointer:" + at + "]"
		}
		switch b["type"] {
		case "header":
			if !textObject(b["text"], maxHeader) {
				return fmt.Sprintf("must be a plain_text object of 1 to %d characters [json-pointer:%s/text]", maxHeader, at)
			}
		case "section":
			if t, has := b["text"]; has && !textObject(t, maxSection) {
				return fmt.Sprintf("must be a plain_text object of 1 to %d characters [json-pointer:%s/text]", maxSection, at)
			}
		case "context", "divider":
		default:
			return "unsupported type [json-pointer:" + at + "/type]"
		}
		if !textsPlain(b) {
			return `every text must be plain_text without "<" [json-pointer:` + at + "]"
		}
	}
	return ""
}

// textObject reports whether v is a plain_text object of at most max
// characters.
func textObject(v any, max int) bool {
	o, isObject := v.(map[string]any)
	if !isObject || o["type"] != "plain_text" {
		return false
	}
	text, isString := o["text"].(string)
	return isString && text != "" && utf8.RuneCountInString(text) <= max
}

// textsPlain reports whether every text object within v is plain_text with
// no "<" in its text.
func textsPlain(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if t := x["type"]; t == "mrkdwn" || t == "plain_text" {
			text, isString := x["text"].(string)
			if t != "plain_text" || !isString || strings.Contains(text, "<") {
				return false
			}
		}
		for _, e := range x {
			if !textsPlain(e) {
				return false
			}
		}
	case []any:
		for _, e := range x {
			if !textsPlain(e) {
				return false
			}
		}
	}
	return true
}

// fail answers a call that fails with kind.
func fail(w http.ResponseWriter, r *http.Request, kind string) {
	switch {
	case kind == "hang":
		<-r.Context().Done()
	case kind == "500":
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "<html><body>Internal Server Error</body></html>\n")
	case kind == "429" || retryKind.MatchString(kind):
		after := "1"
		if m := retryKind.FindStringSubmatch(kind); m != nil {
			after = strings.TrimLeft(m[1], "0")
			if after == "" {
				after = "0"
			}
		}
		w.Header().Set("Retry-After", after)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"ok":false,"error":"ratelimited"}`+"\n")
	default:
		slackError(w, kind)
	}
}

func slackError(w http.ResponseWriter, name string) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": name})
}

func ok(w http.ResponseWriter, fields map[string]any) {
	fields["ok"] = true
	writeJSON(w, http.StatusOK, fields)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) serveMessages(w http.ResponseWriter, _ *http.Request) {
	msgs := s.Messages()
	writeJSON(w, http.StatusOK, map[string]any{"calls": s.Calls(), "messages": msgs})
}

// serveFail handles POST /fail?n=&kind= (FailNext) and
// POST /fail?every=&kind= (FailEvery).
func (s *Server) serveFail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := q.Get("kind")
	if q.Has("n") == q.Has("every") {
		http.Error(w, "give one of n and every", http.StatusBadRequest)
		return
	}
	name := "n"
	if q.Has("every") {
		name = "every"
	}
	n, err := strconv.Atoi(q.Get(name))
	if err != nil || n < 0 || (n > 0 && !ValidKind(kind)) {
		http.Error(w, "n or every must be a count and kind one of 429, 429:N, 500, hang or a Slack error name", http.StatusBadRequest)
		return
	}
	if name == "n" {
		s.FailNext(n, kind)
	} else {
		s.FailEvery(n, kind)
	}
	w.WriteHeader(http.StatusNoContent)
}
