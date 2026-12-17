// Package prom answers one catalogue query from Prometheus's query_range API.
// The address comes only from configuration; nothing read from a response
// (or an alert) is ever followed or used to build a request.
package prom

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/tlsca"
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

// Source reads catalogue queries from one Prometheus. It is used through a
// pointer and must not be copied after its first query.
type Source struct {
	URL       string // base address, from configuration
	TokenFile string // optional; read on every query
	// CAFile is an optional PEM bundle of certificate authorities the
	// server's certificate may be signed by, besides the system's. It is
	// used only when Client is nil. A bundle that cannot be read, or holds
	// no certificate, fails every query as unreachable. The first query
	// that can read it builds the client, which is then kept: a bundle that
	// changes later is not read again, so a rotated bundle takes effect
	// only when the process is restarted.
	CAFile       string
	Client       *http.Client  // nil: a client with sane dial/TLS timeouts
	QueryTimeout time.Duration // 0: 5s

	mu       sync.Mutex
	caClient *http.Client // built from CAFile; nil until that succeeded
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

// newClient returns a client with dial and TLS timeouts; the per-query
// context bounds the rest. A nil tlsConfig trusts the system's authorities.
func newClient(tlsConfig *tls.Config) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		TLSClientConfig:     tlsConfig,
	}}
}

// defaultClient is the client of a Source that has neither Client nor CAFile.
var defaultClient = newClient(nil)

// client returns the HTTP client to query with: Client when set, else the
// default one, or with a CAFile one that differs from it only in also
// trusting the bundle's authorities. A bundle that cannot be used is an
// error, and the next query reads it again, so a bundle corrected in place
// starts to work.
func (s *Source) client() (*http.Client, error) {
	if s.Client != nil {
		return s.Client, nil
	}
	if s.CAFile == "" {
		return defaultClient, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caClient == nil {
		// Only the TLS configuration of tlsca's transport is taken: the
		// rest stays what the default client has.
		t, err := tlsca.Transport(s.CAFile)
		if err != nil {
			return nil, err
		}
		s.caClient = newClient(t.TLSClientConfig)
	}
	return s.caClient, nil
}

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

	all, f := s.fetch(ctx, q.Expand(t), w, q.IsTable())
	if f != nil {
		return failed(f)
	}
	if q.IsTable() {
		rows, observedAt, truncated, f := tableRows(q, all, w.End)
		if f != nil {
			return failed(f)
		}
		if len(rows) == 0 {
			ev.State = evidence.StateMissing
			return ev
		}
		ev.State, ev.Rows, ev.Truncated, ev.ObservedAt = evidence.StateAvailable, rows, truncated, observedAt
		return ev
	}
	var samples []evidence.Sample
	if len(all) == 1 {
		samples = all[0].samples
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
	n := maxDetail
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// series is one result series: its labels and its points inside the window.
type series struct {
	metric  map[string]string
	samples []evidence.Sample
}

// tableRows reduces every series with the query's aggregate and turns the
// ones that have a current value into rows, largest value first. A series
// without the by label, or two with the same label after cleaning, is a bad
// response. observedAt is the newest observation among the rows kept; truncated
// says more than evidence.MaxRows rows existed.
func tableRows(q evidence.Query, all []series, end time.Time) (rows []evidence.Row, observedAt time.Time, truncated bool, f *readError) {
	labels := make([]string, len(all))
	seen := make(map[string]bool, len(all))
	for i, sr := range all {
		raw := sr.metric[q.By]
		label, ok := evidence.CleanLabel(kube.Printable(raw))
		if !ok {
			return nil, time.Time{}, false, fail(evidence.ClassBadResponse, "series %d has no usable %q label", i+1, q.By)
		}
		if seen[label] {
			return nil, time.Time{}, false, fail(evidence.ClassBadResponse, "two series have the %s label %q", q.By, cut(label))
		}
		seen[label], labels[i] = true, label
	}
	type entry struct {
		row evidence.Row
		at  time.Time
	}
	var kept []entry
	for i, sr := range all {
		state, value, at, nonFinite := evidence.Reduce(q, sr.samples, end)
		if nonFinite {
			return nil, time.Time{}, false, fail(evidence.ClassNotANumber, "the value of series %q is NaN or infinite", labels[i])
		}
		if state == evidence.StateAvailable {
			kept = append(kept, entry{evidence.Row{Label: labels[i], Value: value}, at})
		}
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].row.Value != kept[j].row.Value {
			return kept[i].row.Value > kept[j].row.Value
		}
		return kept[i].row.Label < kept[j].row.Label
	})
	if len(kept) > evidence.MaxRows {
		kept, truncated = kept[:evidence.MaxRows], true
	}
	for _, k := range kept {
		rows = append(rows, k.row)
		if k.at.After(observedAt) {
			observedAt = k.at
		}
	}
	return rows, observedAt, truncated, nil
}

// fetch returns the series' points inside the requested grid
// [gridStart, w.End], or a failure. Without table it accepts at most one
// series. w is in whole seconds.
func (s *Source) fetch(ctx context.Context, expr string, w evidence.Window, table bool) ([]series, *readError) {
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

	client, err := s.client()
	if err != nil {
		return nil, fail(evidence.ClassUnreachable, "%v", err)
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
	return parse(body, grid, table)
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
			Metric map[string]string    `json:"metric"`
			Values [][2]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// parse decodes a query_range body into its series, keeping the points that
// lie in w. Unless table is set, more than one series is an error.
func parse(body []byte, w evidence.Window, table bool) ([]series, *readError) {
	var r rangeResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fail(evidence.ClassBadResponse, "decode response: %v", err)
	}
	if r.Status != "success" || r.Data.ResultType != "matrix" {
		return nil, fail(evidence.ClassBadResponse, "response has status %q and result type %q, want success and matrix", r.Status, r.Data.ResultType)
	}
	if n := len(r.Data.Result); n > 1 && !table {
		return nil, fail(evidence.ClassMultipleSeries, "the query returned %d series, want one", n)
	}
	out := make([]series, 0, len(r.Data.Result))
	for _, rs := range r.Data.Result {
		sr := series{metric: rs.Metric}
		for _, p := range rs.Values {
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
			sr.samples = append(sr.samples, evidence.Sample{T: at, V: v})
		}
		out = append(out, sr)
	}
	return out, nil
}
