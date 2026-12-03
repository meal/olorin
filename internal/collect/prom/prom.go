// Package prom answers one catalogue query from Prometheus's query_range API.
// The address comes only from configuration; nothing read from a response
// (or an alert) is ever followed or used to build a request.
package prom

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/meal/olorin/internal/evidence"
)

const (
	sourceName   = "prometheus"
	defaultQuery = 5 * time.Second
	minStep      = 15 * time.Second
	// maxBody is the response size limit; a larger body is a bad response.
	maxBody = 1 << 20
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
	fail := func(class string) evidence.Evidence {
		ev.State, ev.ErrorClass = evidence.StateError, class
		return ev
	}

	samples, class := s.fetch(ctx, q.Expand(t), w)
	if class != "" {
		return fail(class)
	}
	state, value, observedAt, nonFinite := evidence.Reduce(q, samples, w.End)
	if nonFinite {
		return fail(evidence.ClassNotANumber)
	}
	ev.State = state
	if state == evidence.StateAvailable {
		ev.Value, ev.ObservedAt = value, observedAt
	}
	return ev
}

// fetch returns the single series' points inside the window, or an error class.
func (s *Source) fetch(ctx context.Context, expr string, w evidence.Window) ([]evidence.Sample, string) {
	timeout := s.QueryTimeout
	if timeout <= 0 {
		timeout = defaultQuery
	}
	token := ""
	if s.TokenFile != "" {
		b, err := os.ReadFile(s.TokenFile)
		token = strings.TrimSpace(string(b))
		if err != nil || token == "" {
			return nil, evidence.ClassUnreachable
		}
	}
	u, err := url.Parse(s.URL)
	if err != nil {
		return nil, evidence.ClassUnreachable
	}
	u = u.JoinPath("api", "v1", "query_range")
	u.RawQuery = url.Values{
		"query":   {expr},
		"start":   {strconv.FormatInt(w.Start.Unix(), 10)},
		"end":     {strconv.FormatInt(w.End.Unix(), 10)},
		"step":    {strconv.FormatInt(int64(Step(w)/time.Second), 10)},
		"timeout": {timeout.String()},
	}.Encode()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, evidence.ClassUnreachable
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
		return nil, transportClass(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		if c := transportClass(ctx, err); c == evidence.ClassTimeout {
			return nil, c
		}
		return nil, evidence.ClassBadResponse
	}
	switch {
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
		return nil, evidence.ClassBadQuery
	case resp.StatusCode != http.StatusOK, len(body) > maxBody:
		return nil, evidence.ClassBadResponse
	}
	return parse(body, w)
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
func parse(body []byte, w evidence.Window) ([]evidence.Sample, string) {
	var r rangeResponse
	if err := json.Unmarshal(body, &r); err != nil || r.Status != "success" || r.Data.ResultType != "matrix" {
		return nil, evidence.ClassBadResponse
	}
	switch len(r.Data.Result) {
	case 0:
		return nil, ""
	case 1:
	default:
		return nil, evidence.ClassMultipleSeries
	}
	var out []evidence.Sample
	for _, p := range r.Data.Result[0].Values {
		var ts float64
		var raw string
		if json.Unmarshal(p[0], &ts) != nil || json.Unmarshal(p[1], &raw) != nil {
			return nil, evidence.ClassBadResponse
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) { // out of range is ±Inf: not a number
			return nil, evidence.ClassBadResponse
		}
		at := time.UnixMilli(int64(ts * 1000))
		if at.Before(w.Start) || at.After(w.End) {
			continue
		}
		out = append(out, evidence.Sample{T: at, V: v})
	}
	return out, ""
}
