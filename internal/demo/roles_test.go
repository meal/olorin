package demo

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// running is a set of roles started in the background against one context.
type running struct {
	t      *testing.T
	cancel context.CancelFunc
	wg     sync.WaitGroup
	errs   chan error
}

func runRoles(t *testing.T, ctx context.Context, roles ...func(context.Context) error) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	r := &running{t: t, cancel: cancel, errs: make(chan error, len(roles))}
	for _, role := range roles {
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.errs <- role(ctx)
		}()
	}
	t.Cleanup(r.stop)
	return r
}

// stop cancels the roles, waits for them and requires that each returned nil.
func (r *running) stop() {
	r.t.Helper()
	r.cancel()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		r.t.Fatal("roles did not return after cancel")
	}
	for len(r.errs) > 0 {
		if err := <-r.errs; err != nil {
			r.t.Errorf("role returned %v, want nil", err)
		}
	}
}

func metric(t *testing.T, srv *httptest.Server, series string) float64 {
	t.Helper()
	v, _ := sample(t, srv, series)
	return v
}

func TestWorkerProcessesMessages(t *testing.T) {
	_, srv, _ := start(t, Options{})
	for range 5 {
		mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "enqueue")
	}
	runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunWorker(ctx, WorkerOptions{Backend: srv.URL, ID: "w1", Work: 20 * time.Millisecond})
	})
	// one acquisition per message, everything given back and acknowledged
	eventually(t, "five messages processed", func() bool {
		return metric(t, srv, "demo_pool_wait_milliseconds_count") == 5 &&
			metric(t, srv, "demo_pool_connections_free") == 20 &&
			metric(t, srv, `demo_worker_busy{service="demo-worker",worker="w1"}`) == 0 &&
			metric(t, srv, "demo_queue_dequeued_total") == 5
	})
	want(t, srv, "demo_queue_oldest_message_age_seconds", 0)
	want(t, srv, "demo_pool_wait_milliseconds_count", 5)
}

func TestWorkerRenewsConnectionWhileWorking(t *testing.T) {
	// Real clock: a 600 ms lease, 1.5 s of work. Without renewals the
	// connection would lapse and the pool would show it free mid-work.
	b := NewBackend(Options{LeaseTTL: 600 * time.Millisecond})
	real := httptest.NewServer(b.Handler())
	t.Cleanup(real.Close)
	mustStatus(t, post(t, real, "/enqueue"), http.StatusNoContent, "enqueue")
	runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunWorker(ctx, WorkerOptions{Backend: real.URL, ID: "w1", Work: 1500 * time.Millisecond, LeaseTTL: 600 * time.Millisecond})
	})
	eventually(t, "connection taken", func() bool {
		return metric(t, real, "demo_pool_connections_free") == 19
	})
	start := time.Now()
	for time.Since(start) < 1200*time.Millisecond {
		if f := metric(t, real, "demo_pool_connections_free"); f != 19 {
			t.Fatalf("free = %v during work, want 19 (connection lapsed)", f)
		}
		time.Sleep(25 * time.Millisecond)
	}
	eventually(t, "work finished", func() bool {
		return metric(t, real, "demo_pool_connections_free") == 20
	})
}

func TestProducerRate(t *testing.T) {
	_, srv, _ := start(t, Options{})
	begin := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := RunProducer(ctx, ProducerOptions{Backend: srv.URL, Rate: 50}); err != nil {
		t.Fatalf("RunProducer: %v", err)
	}
	elapsed := time.Since(begin).Seconds()
	got := metric(t, srv, "demo_queue_enqueued_total")
	// Judged against the time actually spent, so a slow machine cannot fail it.
	if lo, hi := 0.6*50*elapsed, 1.4*50*elapsed; got < lo || got > hi {
		t.Fatalf("enqueued %v in %.2fs, want between %.0f and %.0f (rate 50/s)", got, elapsed, lo, hi)
	}
}

func TestProducerSkipsFullQueue(t *testing.T) {
	_, srv, _ := start(t, Options{MaxQueue: 3})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := RunProducer(ctx, ProducerOptions{Backend: srv.URL, Rate: 100}); err != nil {
		t.Fatalf("RunProducer: %v", err)
	}
	want(t, srv, "demo_queue_enqueued_total", 3)
}

func TestReportingHoldsAndReleases(t *testing.T) {
	_, srv, _ := start(t, Options{PoolSize: 20})
	r := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunReporting(ctx, ReportingOptions{Backend: srv.URL, Connections: 19})
	})
	eventually(t, "19 connections held", func() bool {
		return metric(t, srv, "demo_pool_connections_free") == 1
	})
	want(t, srv, `demo_pool_connections_in_use{client="reporting"}`, 19)
	r.stop()
	want(t, srv, "demo_pool_connections_free", 20)
}

func TestReportingKeepsConnectionsPastTheLease(t *testing.T) {
	b := NewBackend(Options{PoolSize: 20, LeaseTTL: 600 * time.Millisecond})
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunReporting(ctx, ReportingOptions{Backend: srv.URL, Connections: 5, LeaseTTL: 600 * time.Millisecond})
	})
	eventually(t, "5 connections held", func() bool {
		return metric(t, srv, "demo_pool_connections_free") == 15
	})
	time.Sleep(1800 * time.Millisecond) // three lease times
	want(t, srv, "demo_pool_connections_free", 15)
}

// waitHistogram returns the number of pool acquisitions and how many of them
// took at most le milliseconds.
func waitHistogram(t *testing.T, srv *httptest.Server, le string) (total, within float64) {
	t.Helper()
	return metric(t, srv, "demo_pool_wait_milliseconds_count"),
		metric(t, srv, `demo_pool_wait_milliseconds_bucket{le="`+le+`"}`)
}

// contend runs two workers (100 ms of work each) and a steady producer for
// two seconds, with or without a reporting job holding 19 of 20 connections.
func contend(t *testing.T, withReporting bool) *httptest.Server {
	t.Helper()
	_, srv, _ := start(t, Options{PoolSize: 20})
	if withReporting {
		runRoles(t, context.Background(), func(ctx context.Context) error {
			return RunReporting(ctx, ReportingOptions{Backend: srv.URL, Connections: 19})
		})
		eventually(t, "reporting holds 19", func() bool {
			return metric(t, srv, "demo_pool_connections_free") == 1
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r := runRoles(t, ctx,
		func(ctx context.Context) error {
			return RunWorker(ctx, WorkerOptions{Backend: srv.URL, ID: "w1", Work: 100 * time.Millisecond})
		},
		func(ctx context.Context) error {
			return RunWorker(ctx, WorkerOptions{Backend: srv.URL, ID: "w2", Work: 100 * time.Millisecond})
		},
		func(ctx context.Context) error {
			return RunProducer(ctx, ProducerOptions{Backend: srv.URL, Rate: 20})
		},
	)
	<-ctx.Done()
	r.stop()
	return srv
}

func TestWorkersContendBehindReporting(t *testing.T) {
	// Scenario B: one free connection shared by two workers, 100 ms each.
	srv := contend(t, true)
	total, within := waitHistogram(t, srv, "50")
	// the reporting acquisitions were instantaneous and are in the total too
	if total == 0 || within == total {
		t.Fatalf("with reporting: %v of %v acquisitions took at most 50 ms, want some above", within, total)
	}

	// Scenario A: nothing holds the pool, so nobody waits.
	srv = contend(t, false)
	total, within = waitHistogram(t, srv, "25")
	if total == 0 {
		t.Fatal("without reporting: no acquisitions")
	}
	if within != total {
		t.Fatalf("without reporting: %v of %v acquisitions took at most 25 ms, want all", within, total)
	}
}

func TestClientsSurviveLateBackend(t *testing.T) {
	// Reserve an address, release it, and only serve there after 1.5 s.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	r := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunWorker(ctx, WorkerOptions{Backend: "http://" + addr, ID: "w1", Work: 20 * time.Millisecond})
	})
	time.Sleep(1500 * time.Millisecond)

	b := NewBackend(Options{})
	late := httptest.NewUnstartedServer(b.Handler())
	_ = late.Listener.Close()
	eventually(t, "the reserved address to be free again", func() bool {
		late.Listener, err = net.Listen("tcp", addr)
		return err == nil
	})
	late.Start()
	t.Cleanup(late.Close)

	mustStatus(t, post(t, late, "/enqueue"), http.StatusNoContent, "enqueue")
	eventually(t, "message processed after the late start", func() bool {
		return metric(t, late, "demo_pool_wait_milliseconds_count") == 1 &&
			metric(t, late, "demo_pool_connections_free") == 20
	})
	r.stop() // before the server closes, which waits for blocked requests
}
