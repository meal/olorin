package prom

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meal/olorin/internal/evidence"
)

var target = evidence.Target{Namespace: "staging-demo", Service: "demo-worker", Deployment: "demo-worker"}

func capture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "prometheus", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func serve(t *testing.T, status int, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func query(agg string) evidence.Query {
	return evidence.Query{
		ID: "demo.age", Unit: "seconds", Aggregate: agg,
		Source: "prometheus", Expr: `demo_age{namespace="{{namespace}}",service="{{service}}",deployment="{{deployment}}"}`,
		MaxAge: 2 * time.Minute,
	}
}

// windowEndingAt covers the 15 minutes before end.
func windowEndingAt(end time.Time) evidence.Window {
	return evidence.Window{Start: end.Add(-15 * time.Minute), End: end}
}

func TestHealthy(t *testing.T) {
	srv := serve(t, 200, capture(t, "range-healthy.json"))
	last := time.Unix(1796318647, 0)
	want := map[string]float64{"last": 109, "first": 49, "max": 109, "min": 49, "avg": (49 + 69 + 79 + 99 + 109) / 5.0}
	observed := map[string]int64{"last": 1796318647, "first": 1796318619, "max": 1796318647, "min": 1796318619, "avg": 1796318647}
	for agg, v := range want {
		t.Run(agg, func(t *testing.T) {
			s := &Source{URL: srv.URL}
			w := windowEndingAt(last)
			ev := s.Collect(context.Background(), query(agg), target, w)
			if ev.State != evidence.StateAvailable || ev.Value != v {
				t.Fatalf("got state %v value %v, want available %v (%+v)", ev.State, ev.Value, v, ev)
			}
			if ev.ObservedAt.Unix() != observed[agg] {
				t.Errorf("ObservedAt = %v, want %d", ev.ObservedAt.Unix(), observed[agg])
			}
			if ev.Source != "prometheus" || ev.Link != "prometheus:demo.age" || ev.Unit != "seconds" || ev.QueryID != "demo.age" {
				t.Errorf("metadata wrong: %+v", ev)
			}
			if !ev.Start.Equal(w.Start) || !ev.End.Equal(w.End) || ev.ID != "" || ev.ErrorClass != "" || ev.Detail != "" {
				t.Errorf("window/ID/error fields wrong: %+v", ev)
			}
		})
	}
}

func TestRequest(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		_, _ = w.Write(capture(t, "range-healthy.json"))
	}))
	defer srv.Close()
	end := time.Unix(1796318647, 0)
	w := windowEndingAt(end)
	q := query("last")

	t.Run("no token", func(t *testing.T) {
		got = nil
		s := &Source{URL: srv.URL}
		s.Collect(context.Background(), q, target, w)
		if got == nil {
			t.Fatal("no request")
		}
		if got.URL.Path != "/api/v1/query_range" {
			t.Errorf("path = %s", got.URL.Path)
		}
		v := got.URL.Query()
		if v.Get("query") != q.Expand(target) || !strings.Contains(v.Get("query"), `namespace="staging-demo"`) {
			t.Errorf("query = %q", v.Get("query"))
		}
		if v.Get("start") != fmt.Sprint(w.Start.Unix()) || v.Get("end") != fmt.Sprint(w.End.Unix()) {
			t.Errorf("start/end = %s/%s", v.Get("start"), v.Get("end"))
		}
		if v.Get("step") != "15" || Step(w) != 15*time.Second {
			t.Errorf("step = %q", v.Get("step"))
		}
		if v.Get("timeout") != "5s" {
			t.Errorf("timeout = %q", v.Get("timeout"))
		}
		if _, ok := got.Header["Authorization"]; ok {
			t.Error("Authorization sent without a token file")
		}
	})

	t.Run("token read every query", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(file, []byte("first-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		s := &Source{URL: srv.URL, TokenFile: file}
		s.Collect(context.Background(), q, target, w)
		if h := got.Header.Get("Authorization"); h != "Bearer first-token" {
			t.Errorf("Authorization = %q", h)
		}
		if err := os.WriteFile(file, []byte("  second-token \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.Collect(context.Background(), q, target, w)
		if h := got.Header.Get("Authorization"); h != "Bearer second-token" {
			t.Errorf("Authorization after rotation = %q", h)
		}
	})

	t.Run("unreadable token", func(t *testing.T) {
		got = nil
		s := &Source{URL: srv.URL, TokenFile: filepath.Join(t.TempDir(), "absent")}
		ev := s.Collect(context.Background(), q, target, w)
		if got != nil {
			t.Error("a request was sent without a readable token")
		}
		if ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassUnreachable {
			t.Errorf("got %+v", ev)
		}
	})
}

func TestSeriesEnded(t *testing.T) {
	for _, tc := range []struct {
		file string
		last int64
	}{{"range-target-down.json", 1796318660}, {"range-vanished.json", 1796318646}} {
		t.Run(tc.file, func(t *testing.T) {
			srv := serve(t, 200, capture(t, tc.file))
			s := &Source{URL: srv.URL}
			w := windowEndingAt(time.Unix(tc.last, 0).Add(3 * time.Minute))
			if ev := s.Collect(context.Background(), query("last"), target, w); ev.State != evidence.StateMissing || ev.ErrorClass != "" {
				t.Errorf("last: %+v, want missing", ev)
			}
			if ev := s.Collect(context.Background(), query("first"), target, w); ev.State != evidence.StateAvailable {
				t.Errorf("first: %+v, want available", ev)
			}
		})
	}
}

func TestEmpty(t *testing.T) {
	srv := serve(t, 200, capture(t, "range-empty.json"))
	s := &Source{URL: srv.URL}
	ev := s.Collect(context.Background(), query("last"), target, windowEndingAt(time.Unix(1796318647, 0)))
	if ev.State != evidence.StateMissing {
		t.Errorf("got %+v", ev)
	}
}

func TestMultipleSeries(t *testing.T) {
	srv := serve(t, 200, capture(t, "range-multi.json"))
	s := &Source{URL: srv.URL}
	ev := s.Collect(context.Background(), query("last"), target, windowEndingAt(time.Unix(1796318649, 0)))
	if ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassMultipleSeries {
		t.Errorf("got %+v", ev)
	}
}

func TestBadQuery(t *testing.T) {
	srv := serve(t, 400, capture(t, "range-badquery.json"))
	s := &Source{URL: srv.URL}
	ev := s.Collect(context.Background(), query("last"), target, windowEndingAt(time.Unix(1796318649, 0)))
	if ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassBadQuery {
		t.Errorf("got %+v", ev)
	}
}

func TestPointsOutsideWindowDropped(t *testing.T) {
	srv := serve(t, 200, capture(t, "range-healthy.json"))
	s := &Source{URL: srv.URL}
	// Window covers only the points at ...626 .. ...640; it is one step
	// (15 s) long, so the evaluation grid starts at its start.
	w := evidence.Window{Start: time.Unix(1796318625, 0), End: time.Unix(1796318640, 0)}
	ev := s.Collect(context.Background(), query("max"), target, w)
	if ev.State != evidence.StateAvailable || ev.Value != 99 {
		t.Errorf("got %+v, want max 99 (points after the window dropped)", ev)
	}
	ev = s.Collect(context.Background(), query("first"), target, w)
	if ev.Value != 69 {
		t.Errorf("first = %v, want 69 (points before the window dropped)", ev.Value)
	}
}

// TestConstructedGridEndsAtWindowEnd: Prometheus evaluates at start,
// start+step, … up to end. The request's start is moved forward so that the
// last evaluation falls exactly at the window's end; otherwise the newest
// point could be up to a step older than the end and a short maxAge would
// call a healthy series missing. The server below answers like Prometheus:
// one point per evaluation time of the requested grid.
func TestConstructedGridEndsAtWindowEnd(t *testing.T) {
	var gotStart, gotEnd, gotStep int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query()
		var err error
		if gotStart, err = strconv.ParseInt(v.Get("start"), 10, 64); err != nil {
			t.Errorf("start %q: %v", v.Get("start"), err)
		}
		if gotEnd, err = strconv.ParseInt(v.Get("end"), 10, 64); err != nil {
			t.Errorf("end %q: %v", v.Get("end"), err)
		}
		if gotStep, err = strconv.ParseInt(v.Get("step"), 10, 64); err != nil || gotStep <= 0 {
			t.Errorf("step %q: %v", v.Get("step"), err)
			return
		}
		var points []string
		for at := gotStart; at <= gotEnd; at += gotStep {
			points = append(points, fmt.Sprintf(`[%d,"%d"]`, at, at-gotStart))
		}
		_, _ = w.Write(matrix(strings.Join(points, ",")))
	}))
	t.Cleanup(srv.Close)

	end := time.Unix(1796318647, 0)
	// 59.5 minutes: the step is 59 s, and 3,570 s is not a multiple of it.
	w := evidence.Window{Start: end.Add(-3570 * time.Second), End: end}
	q := query("last")
	q.MaxAge = 15 * time.Second
	ev := (&Source{URL: srv.URL}).Collect(context.Background(), q, target, w)

	if gotStep != 59 || gotEnd != end.Unix() {
		t.Fatalf("request: start %d end %d step %d; want end %d, step 59", gotStart, gotEnd, gotStep, end.Unix())
	}
	if (gotEnd-gotStart)%gotStep != 0 || gotStart < w.Start.Unix() || gotStart-w.Start.Unix() >= gotStep {
		t.Errorf("request start %d: want the latest grid start not before %d with (end-start) %% step == 0", gotStart, w.Start.Unix())
	}
	if ev.State != evidence.StateAvailable || !ev.ObservedAt.Equal(end) {
		t.Errorf("got %+v, want available, observed at the window end %v", ev, end)
	}
	if !ev.Start.Equal(w.Start) || !ev.End.Equal(w.End) {
		t.Errorf("evidence window [%v, %v], want the investigation's [%v, %v]", ev.Start, ev.End, w.Start, w.End)
	}
}

// TestConstructedPointsBeforeTheGridDropped: points are kept only inside the
// window actually requested, [start', end].
func TestConstructedPointsBeforeTheGridDropped(t *testing.T) {
	end := time.Unix(1796318647, 0)
	w := evidence.Window{Start: end.Add(-3570 * time.Second), End: end} // start' = end - 3540 s
	inside := end.Add(-3540 * time.Second).Unix()
	srv := serve(t, 200, matrix(fmt.Sprintf(`[%d,"1"],[%d,"2"],[%d,"3"]`, w.Start.Unix()+10, inside, end.Unix())))
	ev := (&Source{URL: srv.URL}).Collect(context.Background(), query("first"), target, w)
	if ev.State != evidence.StateAvailable || ev.Value != 2 || ev.ObservedAt.Unix() != inside {
		t.Errorf("first = %+v, want 2 observed at %d (the point before the requested start dropped)", ev, inside)
	}
}

func matrix(values string) []byte {
	return []byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[` + values + `]}]}}`)
}

type failure struct {
	name   string
	class  string
	source func(t *testing.T) (*Source, context.Context)
}

func failures() []failure {
	end := func(s *Source) *Source { return s }
	respond := func(status int, body []byte) func(t *testing.T) (*Source, context.Context) {
		return func(t *testing.T) (*Source, context.Context) {
			return end(&Source{URL: serve(t, status, body).URL}), context.Background()
		}
	}
	return []failure{
		{"http 500", evidence.ClassBadResponse, respond(500, []byte(`{"status":"error"}`))},
		{"http 401", evidence.ClassForbidden, respond(401, []byte(`unauthorized`))},
		{"http 403", evidence.ClassForbidden, respond(403, []byte(`forbidden`))},
		{"http 404", evidence.ClassBadResponse, respond(404, []byte(`404 page not found`))},
		{"not json", evidence.ClassBadResponse, respond(200, []byte(`<html>nope</html>`))},
		{"vector", evidence.ClassBadResponse, respond(200, []byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))},
		{"status error with 200", evidence.ClassBadResponse, respond(200, []byte(`{"status":"error","errorType":"x","error":"y"}`))},
		{"bad point", evidence.ClassBadResponse, respond(200, matrix(`[1796318647,"abc"]`))},
		{"NaN", evidence.ClassNotANumber, respond(200, matrix(`[1796318640,"1"],[1796318647,"NaN"]`))},
		{"+Inf", evidence.ClassNotANumber, respond(200, matrix(`[1796318647,"+Inf"]`))},
		{"body over 1 MiB", evidence.ClassBadResponse, respond(200, []byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"pad":"`+strings.Repeat("a", 1<<20)+`"},"values":[[1796318647,"1"]]}]}}`))},
		{"connection refused", evidence.ClassUnreachable, func(t *testing.T) (*Source, context.Context) {
			srv := httptest.NewServer(http.NotFoundHandler())
			url := srv.URL
			srv.Close()
			return &Source{URL: url}, context.Background()
		}},
		{"timeout", evidence.ClassTimeout, func(t *testing.T) (*Source, context.Context) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
			t.Cleanup(func() { close(release); srv.Close() })
			return &Source{URL: srv.URL, QueryTimeout: 50 * time.Millisecond}, context.Background()
		}},
		{"cancelled context", evidence.ClassTimeout, func(t *testing.T) (*Source, context.Context) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return &Source{URL: serve(t, 200, capture(t, "range-healthy.json")).URL}, ctx
		}},
		{"TLS certificate not trusted", evidence.ClassUnreachable, func(t *testing.T) (*Source, context.Context) {
			srv := httptest.NewTLSServer(http.NotFoundHandler())
			t.Cleanup(srv.Close)
			return &Source{URL: srv.URL}, context.Background()
		}},
		{"TLS certificate of an authority outside the bundle", evidence.ClassUnreachable, func(t *testing.T) (*Source, context.Context) {
			srv, _ := serveTLS(t, 200, capture(t, "range-healthy.json"))
			return &Source{URL: srv.URL, CAFile: bundle(t, otherAuthority(t))}, context.Background()
		}},
		{"CA bundle unreadable", evidence.ClassUnreachable, func(t *testing.T) (*Source, context.Context) {
			srv, _ := serveTLS(t, 200, capture(t, "range-healthy.json"))
			return &Source{URL: srv.URL, CAFile: filepath.Join(t.TempDir(), "absent.crt")}, context.Background()
		}},
		{"CA bundle without a certificate", evidence.ClassUnreachable, func(t *testing.T) (*Source, context.Context) {
			srv, _ := serveTLS(t, 200, capture(t, "range-healthy.json"))
			return &Source{URL: srv.URL, CAFile: bundleFile(t, []byte("not a certificate\n"))}, context.Background()
		}},
		{"timeout with a CA bundle", evidence.ClassTimeout, func(t *testing.T) (*Source, context.Context) {
			release := make(chan struct{})
			srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
			t.Cleanup(func() { close(release); srv.Close() })
			return &Source{URL: srv.URL, CAFile: bundle(t, srv.Certificate()), QueryTimeout: 50 * time.Millisecond}, context.Background()
		}},
		{"http 500 with a CA bundle", evidence.ClassBadResponse, func(t *testing.T) (*Source, context.Context) {
			srv, _ := serveTLS(t, 500, []byte(`{"status":"error"}`))
			return &Source{URL: srv.URL, CAFile: bundle(t, srv.Certificate())}, context.Background()
		}},
		{"empty token file", evidence.ClassUnreachable, func(t *testing.T) (*Source, context.Context) {
			file := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(file, []byte(" \n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return &Source{URL: serve(t, 200, capture(t, "range-healthy.json")).URL, TokenFile: file}, context.Background()
		}},
		{"redirect to another host", evidence.ClassBadResponse, func(t *testing.T) (*Source, context.Context) {
			other := serve(t, 200, capture(t, "range-healthy.json"))
			srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
			t.Cleanup(srv.Close)
			return &Source{URL: srv.URL}, context.Background()
		}},
	}
}

func TestConstructedFailures(t *testing.T) {
	w := windowEndingAt(time.Unix(1796318647, 0))
	for _, f := range failures() {
		t.Run(f.name, func(t *testing.T) {
			s, ctx := f.source(t)
			start := time.Now()
			ev := s.Collect(ctx, query("last"), target, w)
			if ev.State != evidence.StateError || ev.ErrorClass != f.class {
				t.Errorf("got state %v class %q, want error/%s", ev.State, ev.ErrorClass, f.class)
			}
			if time.Since(start) > 3*time.Second {
				t.Errorf("took %v", time.Since(start))
			}
		})
	}
}

// TestConstructedNaNInsideTheWindow: histogram_quantile over a rate is NaN
// for every quiet minute. Only the point a last or first value comes from
// decides whether it is a number.
func TestConstructedNaNInsideTheWindow(t *testing.T) {
	w := windowEndingAt(time.Unix(1796318647, 0))
	mid := &Source{URL: serve(t, 200, matrix(`[1796318619,"3"],[1796318633,"NaN"],[1796318647,"5"]`)).URL}
	if ev := mid.Collect(context.Background(), query("last"), target, w); ev.State != evidence.StateAvailable || ev.Value != 5 {
		t.Errorf("last with NaN mid-window: %+v, want available 5", ev)
	}
	if ev := mid.Collect(context.Background(), query("first"), target, w); ev.State != evidence.StateAvailable || ev.Value != 3 {
		t.Errorf("first with NaN mid-window: %+v, want available 3", ev)
	}
	if ev := mid.Collect(context.Background(), query("avg"), target, w); ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassNotANumber {
		t.Errorf("avg with NaN mid-window: %+v, want error/not_a_number", ev)
	}
	last := &Source{URL: serve(t, 200, matrix(`[1796318633,"3"],[1796318647,"NaN"]`)).URL}
	if ev := last.Collect(context.Background(), query("last"), target, w); ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassNotANumber {
		t.Errorf("last with NaN last point: %+v, want error/not_a_number", ev)
	}
}

// TestFailureDetail: every failure carries a fixed class and, for the log
// only, the underlying error text in Detail. The controller never stores or
// renders Detail.
func TestFailureDetail(t *testing.T) {
	classes := map[string]bool{
		evidence.ClassUnreachable: true, evidence.ClassTimeout: true, evidence.ClassBadQuery: true,
		evidence.ClassMultipleSeries: true, evidence.ClassBadResponse: true, evidence.ClassNotANumber: true,
		evidence.ClassSourceDisabled: true, evidence.ClassForbidden: true,
	}
	details := map[string]string{
		"http 401": "401", "http 403": "403", "http 404": "404", "http 500": "500",
		"TLS certificate not trusted": "certificate", "empty token file": "empty",
		"TLS certificate of an authority outside the bundle": "certificate",
		"CA bundle unreadable":                               "read CA file", "CA bundle without a certificate": "holds no PEM certificate",
		"http 500 with a CA bundle": "500",
		"unreadable token":          "token", "connection refused": "refused", "bad query": "400",
		"multiple": "series",
	}
	w := windowEndingAt(time.Unix(1796318647, 0))
	all := failures()
	all = append(all,
		failure{"bad query", evidence.ClassBadQuery, func(t *testing.T) (*Source, context.Context) {
			return &Source{URL: serve(t, 400, capture(t, "range-badquery.json")).URL}, context.Background()
		}},
		failure{"multiple", evidence.ClassMultipleSeries, func(t *testing.T) (*Source, context.Context) {
			return &Source{URL: serve(t, 200, capture(t, "range-multi.json")).URL}, context.Background()
		}},
		failure{"unreadable token", evidence.ClassUnreachable, func(t *testing.T) (*Source, context.Context) {
			return &Source{URL: "http://127.0.0.1:1", TokenFile: filepath.Join(t.TempDir(), "none")}, context.Background()
		}},
	)
	for _, f := range all {
		t.Run(f.name, func(t *testing.T) {
			s, ctx := f.source(t)
			ev := s.Collect(ctx, query("last"), target, w)
			if ev.State != evidence.StateError {
				t.Fatalf("state = %v", ev.State)
			}
			if !classes[ev.ErrorClass] || ev.ErrorClass != f.class {
				t.Errorf("ErrorClass %q, want %s", ev.ErrorClass, f.class)
			}
			if ev.Detail == "" || !strings.Contains(ev.Detail, details[f.name]) {
				t.Errorf("Detail = %q, want the underlying error (containing %q)", ev.Detail, details[f.name])
			}
			if len(ev.Detail) > 512 {
				t.Errorf("Detail is %d bytes, want at most 512", len(ev.Detail))
			}
		})
	}
}

func TestStep(t *testing.T) {
	now := time.Unix(1796318647, 0)
	for _, tc := range []struct{ window, want time.Duration }{
		{15*time.Minute + 30*time.Second, 15 * time.Second},
		{time.Hour, 60 * time.Second},
		{10 * time.Second, 15 * time.Second},
	} {
		if got := Step(evidence.Window{Start: now.Add(-tc.window), End: now}); got != tc.want {
			t.Errorf("Step(%v) = %v, want %v", tc.window, got, tc.want)
		}
	}
}

func tableQuery() evidence.Query {
	q := query("last")
	q.Shape, q.By = evidence.ShapeTable, "client"
	return q
}

// seriesBody builds a matrix body (constructed, not captured): each entry is
// a metric JSON object and the timestamp of its one point.
func seriesBody(entries ...[2]string) []byte {
	parts := make([]string, 0, len(entries))
	for i, e := range entries {
		parts = append(parts, fmt.Sprintf(`{"metric":%s,"values":[[%s,"%d"]]}`, e[0], e[1], i+1))
	}
	return []byte(`{"status":"success","data":{"resultType":"matrix","result":[` + strings.Join(parts, ",") + `]}}`)
}

func collectTable(t *testing.T, body []byte, end int64) evidence.Evidence {
	t.Helper()
	s := &Source{URL: serve(t, 200, body).URL}
	return s.Collect(context.Background(), tableQuery(), target, windowEndingAt(time.Unix(end, 0)))
}

// TestTable reads range-table.json, a synthetic body in the shape of
// range-multi.json with three series labelled by client.
func TestTable(t *testing.T) {
	body := capture(t, "range-table.json")
	ev := collectTable(t, body, 1796318647)
	if ev.State != evidence.StateAvailable || ev.ErrorClass != "" {
		t.Fatalf("got %+v, want available", ev)
	}
	want := []evidence.Row{{Label: "api", Value: 9}, {Label: "worker-2", Value: 9}, {Label: "report", Value: 4}}
	if !reflect.DeepEqual(ev.Rows, want) {
		t.Errorf("rows = %v, want %v (value descending, then label)", ev.Rows, want)
	}
	if ev.Value != 0 || ev.Truncated || ev.ObservedAt.Unix() != 1796318647 {
		t.Errorf("value %v truncated %v observed %v, want 0, false, 1796318647", ev.Value, ev.Truncated, ev.ObservedAt.Unix())
	}
	if ev.Link != "prometheus:demo.age" || ev.Unit != "seconds" {
		t.Errorf("metadata wrong: %+v", ev)
	}

	// The same body read as a scalar is still the error it always was.
	s := &Source{URL: serve(t, 200, body).URL}
	sc := s.Collect(context.Background(), query("last"), target, windowEndingAt(time.Unix(1796318647, 0)))
	if sc.State != evidence.StateError || sc.ErrorClass != evidence.ClassMultipleSeries || sc.Rows != nil {
		t.Errorf("scalar read of a table body: %+v, want multiple_series", sc)
	}
}

func TestTableAggregatePerSeries(t *testing.T) {
	// Each series is reduced with the query's aggregate: the minimum of
	// worker-2's 8, 9, 9 is 8 and of report's 3, 4, 4 is 3.
	q := tableQuery()
	q.Aggregate = "min"
	s := &Source{URL: serve(t, 200, capture(t, "range-table.json")).URL}
	ev := s.Collect(context.Background(), q, target, windowEndingAt(time.Unix(1796318647, 0)))
	want := []evidence.Row{{Label: "api", Value: 9}, {Label: "worker-2", Value: 8}, {Label: "report", Value: 3}}
	if !reflect.DeepEqual(ev.Rows, want) {
		t.Errorf("min rows = %v, want %v", ev.Rows, want)
	}
}

func TestTableTruncated(t *testing.T) {
	// Constructed: twelve series, values 1..12.
	var entries [][2]string
	for i := 0; i < 12; i++ {
		entries = append(entries, [2]string{fmt.Sprintf(`{"client":"c%02d"}`, i), "1796318647"})
	}
	ev := collectTable(t, seriesBody(entries...), 1796318647)
	if ev.State != evidence.StateAvailable || len(ev.Rows) != evidence.MaxRows || !ev.Truncated {
		t.Fatalf("got %d rows truncated %v state %v, want %d rows truncated", len(ev.Rows), ev.Truncated, ev.State, evidence.MaxRows)
	}
	if ev.Rows[0].Label != "c11" || ev.Rows[0].Value != 12 || ev.Rows[9].Value != 3 {
		t.Errorf("rows = %v, want the ten largest, largest first", ev.Rows)
	}
}

func TestTableBadResponse(t *testing.T) {
	cases := map[string][][2]string{
		"series without the by label": {{`{"client":"a"}`, "1796318647"}, {`{"job":"demo"}`, "1796318647"}},
		"duplicate label value":       {{`{"client":"a"}`, "1796318647"}, {`{"client":"a","job":"x"}`, "1796318647"}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			ev := collectTable(t, seriesBody(entries...), 1796318647)
			if ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassBadResponse || ev.Rows != nil {
				t.Errorf("got %+v, want bad_response", ev)
			}
		})
	}
}

func TestTableStaleSeries(t *testing.T) {
	end := int64(1796318647)
	stale := strconv.FormatInt(end-600, 10) // older than maxAge (2m)
	fresh := strconv.FormatInt(end, 10)

	ev := collectTable(t, seriesBody([2]string{`{"client":"old"}`, stale}, [2]string{`{"client":"new"}`, fresh}), end)
	if ev.State != evidence.StateAvailable || len(ev.Rows) != 1 || ev.Rows[0].Label != "new" || ev.Truncated {
		t.Errorf("one stale series: %+v, want only the fresh row", ev)
	}
	ev = collectTable(t, seriesBody([2]string{`{"client":"a"}`, stale}, [2]string{`{"client":"b"}`, stale}), end)
	if ev.State != evidence.StateMissing || ev.Rows != nil || ev.ErrorClass != "" {
		t.Errorf("all stale: %+v, want missing", ev)
	}
	ev = collectTable(t, capture(t, "range-empty.json"), end)
	if ev.State != evidence.StateMissing {
		t.Errorf("no series: %+v, want missing", ev)
	}
}

// TestTableLabels uses constructed label values: punctuation, a newline, a
// non-ASCII one and a long one. Labels are reduced to letters, digits and
// _ . : / - and cut to 63 bytes.
func TestTableLabels(t *testing.T) {
	long := strings.Repeat("a", 80)
	ev := collectTable(t, seriesBody(
		[2]string{`{"client":"reporting 19, worker"}`, "1796318647"},
		[2]string{`{"client":"line\none"}`, "1796318647"},
		[2]string{`{"client":"` + long + `"}`, "1796318647"},
		[2]string{`{"client":"a=b;(c)é"}`, "1796318647"},
		[2]string{`{"client":"ok.name:1/x-y_z"}`, "1796318647"},
	), 1796318647)
	if ev.State != evidence.StateAvailable || len(ev.Rows) != 5 {
		t.Fatalf("got %+v", ev)
	}
	got := map[string]bool{}
	for _, r := range ev.Rows {
		got[r.Label] = true
		if !evidence.ValidLabel(r.Label) {
			t.Errorf("label %q is not valid", r.Label)
		}
	}
	for _, want := range []string{"reporting_19__worker", "line_one", strings.Repeat("a", 63), "a_b__c__", "ok.name:1/x-y_z"} {
		if !got[want] {
			t.Errorf("labels = %v, lack %q", ev.Rows, want)
		}
	}

	for name, entries := range map[string][][2]string{
		"equal after cleaning": {{`{"client":"a\nb"}`, "1796318647"}, {`{"client":"a b"}`, "1796318647"}},
		"only replaced":        {{`{"client":"\n"}`, "1796318647"}},
		"only punctuation":     {{`{"client":" , "}`, "1796318647"}},
		"empty":                {{`{"client":""}`, "1796318647"}},
	} {
		ev = collectTable(t, seriesBody(entries...), 1796318647)
		if ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassBadResponse {
			t.Errorf("%s: %+v, want bad_response", name, ev)
		}
	}
}

// TestTableObservedAtOfKeptRows is constructed: twelve series; the two
// smallest, which are cut, carry the newest samples.
func TestTableObservedAtOfKeptRows(t *testing.T) {
	end := int64(1796318647)
	var entries [][2]string
	for i := 0; i < 12; i++ {
		at := end - 30
		if i < 2 { // values 1 and 2: dropped
			at = end
		}
		entries = append(entries, [2]string{fmt.Sprintf(`{"client":"c%02d"}`, i), strconv.FormatInt(at, 10)})
	}
	ev := collectTable(t, seriesBody(entries...), end)
	if len(ev.Rows) != evidence.MaxRows || !ev.Truncated {
		t.Fatalf("got %d rows, truncated %v", len(ev.Rows), ev.Truncated)
	}
	if ev.ObservedAt.Unix() != end-30 {
		t.Errorf("ObservedAt = %d, want %d (latest among the kept rows)", ev.ObservedAt.Unix(), end-30)
	}
}

// The TLS tests below are constructed. Their Prometheus is a
// net/http/httptest server: it presents that package's built-in certificate,
// which is its own authority and which no system trusts.

// serveTLS starts an https server that answers every request with status and
// body, and counts the requests that reach its handler.
func serveTLS(t *testing.T, status int, body []byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are expected
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, hits
}

// bundleFile writes content as a CA file and returns its path.
func bundleFile(t *testing.T, content []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func certPEM(certs ...*x509.Certificate) []byte {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return out
}

// bundle writes the certificates as a PEM CA file and returns its path.
func bundle(t *testing.T, certs ...*x509.Certificate) string {
	t.Helper()
	return bundleFile(t, certPEM(certs...))
}

// otherAuthority is a self-signed authority made here. No server presents a
// certificate it signed.
func otherAuthority(t *testing.T) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "another authority"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// unreachable fails the test unless ev is an unreachable error whose Detail
// holds detail.
func unreachable(t *testing.T, ev evidence.Evidence, detail string) {
	t.Helper()
	if ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassUnreachable {
		t.Errorf("got state %v class %q, want error/unreachable (%+v)", ev.State, ev.ErrorClass, ev)
	}
	if !strings.Contains(ev.Detail, detail) {
		t.Errorf("Detail = %q, want the reason (containing %q)", ev.Detail, detail)
	}
}

// healthy fails the test unless ev is the last value of range-healthy.json.
func healthy(t *testing.T, ev evidence.Evidence) {
	t.Helper()
	if ev.State != evidence.StateAvailable || ev.Value != 109 || ev.ErrorClass != "" || ev.Detail != "" {
		t.Errorf("got %+v, want available 109", ev)
	}
}

// TestCAFile: a Prometheus whose certificate a private authority signed is
// unreachable without that authority, answers with a bundle that holds it,
// and stays unreachable with a bundle that holds only another.
func TestCAFile(t *testing.T) {
	srv, hits := serveTLS(t, 200, capture(t, "range-healthy.json"))
	w := windowEndingAt(time.Unix(1796318647, 0))
	collect := func(caFile string) evidence.Evidence {
		return (&Source{URL: srv.URL, CAFile: caFile}).Collect(context.Background(), query("last"), target, w)
	}

	unreachable(t, collect(""), "certificate")
	if n := hits.Load(); n != 0 {
		t.Errorf("without the bundle %d requests reached the server, want 0", n)
	}

	healthy(t, collect(bundle(t, srv.Certificate())))
	if n := hits.Load(); n != 1 {
		t.Errorf("with the bundle %d requests reached the server, want 1", n)
	}

	unreachable(t, collect(bundle(t, otherAuthority(t))), "certificate")
	if n := hits.Load(); n != 1 {
		t.Errorf("with another authority's bundle a request reached the server (%d in total, want 1)", n)
	}

	healthy(t, collect(bundle(t, otherAuthority(t), srv.Certificate())))
	if n := hits.Load(); n != 2 {
		t.Errorf("with a bundle of two authorities %d requests reached the server in total, want 2", n)
	}
}

// TestCAFileUnusable: a bundle that cannot be read, or holds no certificate,
// makes every query unreachable with the reason in Detail, and no request is
// sent: not over TLS and not to an http address either.
func TestCAFileUnusable(t *testing.T) {
	tlsSrv, tlsHits := serveTLS(t, 200, capture(t, "range-healthy.json"))
	var plainHits atomic.Int32
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
		_, _ = w.Write(capture(t, "range-healthy.json"))
	}))
	t.Cleanup(plainSrv.Close)
	w := windowEndingAt(time.Unix(1796318647, 0))

	absent := filepath.Join(t.TempDir(), "absent.crt")
	dir := t.TempDir()
	empty := bundleFile(t, nil)
	text := bundleFile(t, []byte("-----BEGIN CERTIFICATE-----\nnot a certificate\n"))
	for _, tc := range []struct{ name, file, detail string }{
		{"absent file", absent, "read CA file: open " + absent},
		{"directory", dir, "read CA file: read " + dir},
		{"empty file", empty, "CA file " + empty + " holds no PEM certificate"},
		{"no certificate", text, "CA file " + text + " holds no PEM certificate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, url := range []string{tlsSrv.URL, plainSrv.URL} {
				s := &Source{URL: url, CAFile: tc.file}
				for range 3 { // every query, not only the first
					unreachable(t, s.Collect(context.Background(), query("last"), target, w), tc.detail)
				}
			}
		})
	}
	if tlsHits.Load() != 0 || plainHits.Load() != 0 {
		t.Errorf("%d https and %d http requests were sent with an unusable bundle, want none", tlsHits.Load(), plainHits.Load())
	}
}

// TestCAFileBuiltOnce: the first query that can read the bundle builds the
// client; later queries use that client and do not read the file again.
func TestCAFileBuiltOnce(t *testing.T) {
	srv, hits := serveTLS(t, 200, capture(t, "range-healthy.json"))
	w := windowEndingAt(time.Unix(1796318647, 0))
	file := bundle(t, srv.Certificate())
	s := &Source{URL: srv.URL, CAFile: file}

	healthy(t, s.Collect(context.Background(), query("last"), target, w))
	first, err := s.client()
	if err != nil || first == nil || first == defaultClient {
		t.Fatalf("client() = %v, %v; want the client built from the bundle", first, err)
	}

	if err := os.WriteFile(file, []byte("no longer a bundle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	healthy(t, s.Collect(context.Background(), query("last"), target, w))
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	healthy(t, s.Collect(context.Background(), query("last"), target, w))

	if again, err := s.client(); err != nil || again != first {
		t.Errorf("client() = %p, %v after three queries; want the first client %p", again, err, first)
	}
	if n := hits.Load(); n != 3 {
		t.Errorf("%d requests reached the server, want 3", n)
	}
}

// TestCAFileRepairedInPlace: a failed build is not kept. The next query
// reads the file again, so a bundle corrected in its ConfigMap starts to
// work without a restart of the operator.
func TestCAFileRepairedInPlace(t *testing.T) {
	srv, hits := serveTLS(t, 200, capture(t, "range-healthy.json"))
	w := windowEndingAt(time.Unix(1796318647, 0))
	file := bundleFile(t, []byte("not a certificate\n"))
	s := &Source{URL: srv.URL, CAFile: file}

	unreachable(t, s.Collect(context.Background(), query("last"), target, w), "holds no PEM certificate")
	unreachable(t, s.Collect(context.Background(), query("last"), target, w), "holds no PEM certificate")
	if err := os.WriteFile(file, certPEM(srv.Certificate()), 0o600); err != nil {
		t.Fatal(err)
	}
	healthy(t, s.Collect(context.Background(), query("last"), target, w))
	if n := hits.Load(); n != 1 {
		t.Errorf("%d requests reached the server, want 1", n)
	}
}

// TestCAFileOnlyWithoutClient: a Client that was set is used as it is; the
// bundle is not read.
func TestCAFileOnlyWithoutClient(t *testing.T) {
	srv, _ := serveTLS(t, 200, capture(t, "range-healthy.json"))
	w := windowEndingAt(time.Unix(1796318647, 0))
	absent := filepath.Join(t.TempDir(), "absent.crt")

	s := &Source{URL: srv.URL, CAFile: absent, Client: srv.Client()}
	healthy(t, s.Collect(context.Background(), query("last"), target, w))

	// The other way round: a Client that does not trust the server is not
	// given the bundle's authorities.
	s = &Source{URL: srv.URL, CAFile: bundle(t, srv.Certificate()), Client: &http.Client{Transport: &http.Transport{}}}
	unreachable(t, s.Collect(context.Background(), query("last"), target, w), "certificate")
}

// TestCAFileClientIsTheDefaultOne: the client built from a bundle differs
// from the default client in the authorities it trusts and in nothing a
// query depends on: the same timeouts, the same proxy rule, HTTP/1.1.
func TestCAFileClientIsTheDefaultOne(t *testing.T) {
	srv, _ := serveTLS(t, 200, nil)
	c, err := (&Source{URL: srv.URL, CAFile: bundle(t, srv.Certificate())}).client()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", c.Transport)
	}
	def := defaultClient.Transport.(*http.Transport)
	if got == def {
		t.Fatal("the default client's transport was changed in place")
	}
	if def.TLSClientConfig != nil {
		t.Errorf("the default client got a TLS configuration: %+v", def.TLSClientConfig)
	}
	if got.TLSClientConfig == nil || got.TLSClientConfig.RootCAs == nil || got.TLSClientConfig.InsecureSkipVerify {
		t.Errorf("TLSClientConfig = %+v, want RootCAs and verification", got.TLSClientConfig)
	}
	if got.TLSHandshakeTimeout != def.TLSHandshakeTimeout || got.TLSHandshakeTimeout != 5*time.Second {
		t.Errorf("TLSHandshakeTimeout = %v, want the default client's %v", got.TLSHandshakeTimeout, def.TLSHandshakeTimeout)
	}
	if got.Proxy == nil || got.DialContext == nil {
		t.Error("the transport has no proxy rule or no dialer")
	}
	if got.ForceAttemptHTTP2 != def.ForceAttemptHTTP2 || got.Protocols != nil || def.Protocols != nil {
		t.Errorf("ForceAttemptHTTP2 %v, Protocols %v; want the default client's %v, %v", got.ForceAttemptHTTP2, got.Protocols, def.ForceAttemptHTTP2, def.Protocols)
	}
	if got.MaxIdleConns != def.MaxIdleConns || got.MaxIdleConnsPerHost != def.MaxIdleConnsPerHost || got.MaxConnsPerHost != def.MaxConnsPerHost ||
		got.IdleConnTimeout != def.IdleConnTimeout || got.ResponseHeaderTimeout != def.ResponseHeaderTimeout ||
		got.DisableKeepAlives != def.DisableKeepAlives || got.DisableCompression != def.DisableCompression {
		t.Errorf("connection settings differ from the default client's:\n got %+v\nwant %+v", got, def)
	}
	if c.Timeout != defaultClient.Timeout {
		t.Errorf("Timeout = %v, want the default client's %v", c.Timeout, defaultClient.Timeout)
	}

	// A server that offers HTTP/2 (its own client is answered with it) is
	// spoken to with HTTP/1.1, as the default client does.
	h2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	h2.EnableHTTP2 = true
	h2.StartTLS()
	t.Cleanup(h2.Close)
	proto := func(c *http.Client) string {
		t.Helper()
		resp, err := c.Get(h2.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := proto(h2.Client()); got != "HTTP/2.0" {
		t.Fatalf("the test server answered its own client with %s, want HTTP/2.0", got)
	}
	if got := proto(c); got != "HTTP/1.1" {
		t.Errorf("the client built from a bundle spoke %s, want HTTP/1.1", got)
	}
}

// TestCAFileNoRedirect: the client built from a bundle follows no redirect
// either.
func TestCAFileNoRedirect(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		_, _ = w.Write(capture(t, "range-healthy.json"))
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewTLSServer(http.RedirectHandler(other.URL, http.StatusFound))
	t.Cleanup(srv.Close)

	s := &Source{URL: srv.URL, CAFile: bundle(t, srv.Certificate())}
	ev := s.Collect(context.Background(), query("last"), target, windowEndingAt(time.Unix(1796318647, 0)))
	if ev.State != evidence.StateError || ev.ErrorClass != evidence.ClassBadResponse {
		t.Errorf("got %+v, want error/bad_response", ev)
	}
	if n := otherHits.Load(); n != 0 {
		t.Errorf("the redirect was followed: %d requests reached the other server", n)
	}
}

// TestCAFileConcurrent: queries may run at the same time, also the first
// ones; they share one client.
func TestCAFileConcurrent(t *testing.T) {
	srv, hits := serveTLS(t, 200, capture(t, "range-healthy.json"))
	w := windowEndingAt(time.Unix(1796318647, 0))
	s := &Source{URL: srv.URL, CAFile: bundle(t, srv.Certificate())}

	const n = 16
	clients := make([]*http.Client, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			healthy(t, s.Collect(context.Background(), query("last"), target, w))
			clients[i], _ = s.client()
		})
	}
	wg.Wait()
	for i, c := range clients {
		if c == nil || c != clients[0] {
			t.Errorf("query %d used client %p, want the one client %p", i, c, clients[0])
		}
	}
	if got := hits.Load(); got != n {
		t.Errorf("%d requests reached the server, want %d", got, n)
	}
}
