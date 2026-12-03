// Package prom answers one catalogue query from Prometheus's query_range API.
// The address comes only from configuration; nothing read from a response
// (or an alert) is ever followed or used to build a request.
package prom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/meal/olorin/internal/evidence"
)

const (
	sourceName   = "prometheus"
	defaultQuery = 5 * time.Second
	minStep      = 15 * time.Second
	// maxBody is the response size limit; a larger body is a bad response.
	maxBody = 1 << 20
	// maxDetail caps the error text kept in Evidence.Detail for the log.
	maxDetail = 512
)

// Source reads catalogue queries from one Prometheus.
type Source struct {
	URL          string        // base address, from configuration
	TokenFile    string        // optional; read on every query
	Client       *http.Client  // nil: a client with sane dial/TLS timeouts
	QueryTimeout time.Duration // 0: 5s
}

var _ evidence.LiveSource = (*Source)(nil)

// Step is the query resolution for w: max(15s, window/60), in whole seconds.
func Step(w evidence.Window) time.Duration {
	step := (w.End.Sub(w.Start) / 60).Truncate(time.Second)
	return max(step, minStep)
}

// gridStart is the start sent to Prometheus: the latest time not before
// w.Start from which whole steps reach w.End exactly. Prometheus evaluates at
// start, start+step, … ≤ end, so the last evaluation is then at the window's
// end and no newer state can fall between it and the end.
func gridStart(w evidence.Window, step time.Duration) time.Time {
	steps := w.End.Sub(w.Start) / step
	return w.End.Add(-steps * step)
}

// defaultClient has dial and TLS timeouts; the per-query context bounds the rest.
var defaultClient = &http.Client{Transport: &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	TLSHandshakeTimeout: 5 * time.Second,
}}

// Collect runs the query over the window and reduces the series to one value.
func (s *Source) Collect(ctx context.Context, q evidence.Query, t evidence.Target, w evidence.Window) evidence.Evidence {
	ev := evidence.Evidence{
		Source:  sourceName,
		QueryID: q.ID,
		Unit:    q.Unit,
		Start:   w.Start,
		End:     w.End,
		Link:    "prometheus:" + q.ID,
	}
	failed := func(f *readError) evidence.Evidence {
		ev.State, ev.ErrorClass, ev.Detail = evidence.StateError, f.class, cut(f.detail)
		return ev
	}

	samples, f := s.fetch(ctx, q.Expand(t), w)
	if f != nil {
		return failed(f)
	}
	state, value, observedAt, nonFinite := evidence.Reduce(q, samples, w.End)
	if nonFinite {
		return failed(fail(evidence.ClassNotANumber, "the value is NaN or infinite"))
	}
	ev.State = state
	if state == evidence.StateAvailable {
		ev.Value, ev.ObservedAt = value, observedAt
	}
	return ev
}

// readError is a failed read: its class, which is stored, and the underlying
// error text, which only reaches the log.
type readError struct{ class, detail string }

func fail(class, format string, args ...any) *readError {
	return &readError{class, fmt.Sprintf(format, args...)}
}

// cut bounds a detail to maxDetail bytes on a rune boundary.
func cut(s string) string {
	if len(s) <= maxDetail {
		return s
	}
	n := maxDetail
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// fetch returns the single series' points inside the requested grid
// [gridStart, w.End], or a failure. w is in whole seconds.
func (s *Source) fetch(ctx context.Context, expr string, w evidence.Window) ([]evidence.Sample, *readError) {
	timeout := s.QueryTimeout
	if timeout <= 0 {
		timeout = defaultQuery
	}
	token := ""
	if s.TokenFile != "" {
		b, err := os.ReadFile(s.TokenFile)
		if err != nil {
			return nil, fail(evidence.ClassUnreachable, "read token file: %v", err)
		}
		if token = strings.TrimSpace(string(b)); token == "" {
			return nil, fail(evidence.ClassUnreachable, "token file %s is empty", s.TokenFile)
		}
	}
	u, err := url.Parse(s.URL)
	if err != nil {
		return nil, fail(evidence.ClassUnreachable, "parse address: %v", err)
	}
	step := Step(w)
	grid := evidence.Window{Start: gridStart(w, step), End: w.End}
	u = u.JoinPath("api", "v1", "query_range")
	u.RawQuery = url.Values{
		"query":   {expr},
		"start":   {strconv.FormatInt(grid.Start.Unix(), 10)},
		"end":     {strconv.FormatInt(grid.End.Unix(), 10)},
		"step":    {strconv.FormatInt(int64(step/time.Second), 10)},
		"timeout": {timeout.String()},
	}.Encode()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fail(evidence.ClassUnreachable, "build request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := s.Client
	if client == nil {
		client = defaultClient
	}
	c := *client // never follow a redirect: the address is configuration only
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return nil, fail(transportClass(ctx, err), "%v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		if c := transportClass(ctx, err); c == evidence.ClassTimeout {
			return nil, fail(c, "read response: %v", err)
		}
		return nil, fail(evidence.ClassBadResponse, "read response: %v", err)
	}
	status := func(class string) *readError {
		return fail(class, "HTTP %s: %s", resp.Status, cut(strings.ToValidUTF8(string(body), "")))
	}
	switch {
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
		return nil, status(evidence.ClassBadQuery)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, status(evidence.ClassForbidden)
	case resp.StatusCode != http.StatusOK:
		return nil, status(evidence.ClassBadResponse)
	case len(body) > maxBody:
		return nil, fail(evidence.ClassBadResponse, "response body is larger than %d bytes", maxBody)
	}
	return parse(body, grid)
}

// transportClass maps a failed request to timeout (deadline, cancellation) or unreachable.
func transportClass(ctx context.Context, err error) string {
	var ne net.Error
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		(errors.As(err, &ne) && ne.Timeout()) {
		return evidence.ClassTimeout
	}
	return evidence.ClassUnreachable
}

type rangeResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Values [][2]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// parse decodes a query_range body into the points of its one series that lie in w.
func parse(body []byte, w evidence.Window) ([]evidence.Sample, *readError) {
	var r rangeResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fail(evidence.ClassBadResponse, "decode response: %v", err)
	}
	if r.Status != "success" || r.Data.ResultType != "matrix" {
		return nil, fail(evidence.ClassBadResponse, "response has status %q and result type %q, want success and matrix", r.Status, r.Data.ResultType)
	}
	switch len(r.Data.Result) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, fail(evidence.ClassMultipleSeries, "the query returned %d series, want one", len(r.Data.Result))
	}
	var out []evidence.Sample
	for _, p := range r.Data.Result[0].Values {
		var ts float64
		var raw string
		if json.Unmarshal(p[0], &ts) != nil || json.Unmarshal(p[1], &raw) != nil {
			return nil, fail(evidence.ClassBadResponse, "malformed point %s", cut(string(p[0])+","+string(p[1])))
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) { // out of range is ±Inf: not a number
			return nil, fail(evidence.ClassBadResponse, "point value: %v", err)
		}
		at := time.UnixMilli(int64(ts * 1000))
		if at.Before(w.Start) || at.After(w.End) {
			continue
		}
		out = append(out, evidence.Sample{T: at, V: v})
	}
	return out, nil
}
