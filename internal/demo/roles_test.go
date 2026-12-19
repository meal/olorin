package demo

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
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
	_, srv, clock := start(t, Options{})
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
			metric(t, srv, "demo_queue_dequeued_total") == 5
	})
	// idle once busyAfterAck has passed since the last ack
	clock.Advance(busyAfterAck)
	eventually(t, "worker idle", func() bool {
		return metric(t, srv, `demo_worker_busy{service="demo-worker",worker="w1"}`) == 0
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
	// The reporting acquisitions were instantaneous and are in the total too;
	// still, a clear share of all acquisitions (at least a fifth) waited
	// longer than 50 ms.
	t.Logf("with reporting: %v of %v acquisitions took more than 50 ms", total-within, total)
	if total == 0 || (total-within) < total/5 {
		t.Fatalf("with reporting: %v of %v acquisitions took more than 50 ms, want at least a fifth", total-within, total)
	}

	// Scenario A: nothing holds the pool, so nobody waits. One scheduler stall
	// may delay a single acquisition; at least nine in ten take at most 25 ms.
	srv = contend(t, false)
	total, within = waitHistogram(t, srv, "25")
	if total == 0 {
		t.Fatal("without reporting: no acquisitions")
	}
	t.Logf("without reporting: %v of %v acquisitions took at most 25 ms", within, total)
	if within < 0.9*total {
		t.Fatalf("without reporting: %v of %v acquisitions took at most 25 ms, want at least 90%%", within, total)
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

const shortLease = 600 * time.Millisecond

func TestReportingRenewsWhileStillAcquiring(t *testing.T) {
	// Another job holds 18 of 20, so reporting (wants 5) gets only 2 and must
	// keep waiting for more across several lease times without its 2 lapsing.
	b := NewBackend(Options{PoolSize: 20, LeaseTTL: shortLease})
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	other := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunReporting(ctx, ReportingOptions{Backend: srv.URL, Connections: 18, ID: "other", LeaseTTL: shortLease})
	})
	eventually(t, "the other job holds 18", func() bool {
		return metric(t, srv, "demo_pool_connections_free") == 2
	})
	mine := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunReporting(ctx, ReportingOptions{Backend: srv.URL, Connections: 5, ID: "r", LeaseTTL: shortLease})
	})
	eventually(t, "reporting holds the 2 that are free", func() bool {
		return metric(t, srv, "demo_pool_connections_free") == 0
	})
	begin := time.Now()
	for time.Since(begin) < 3*shortLease {
		// "other" is also client "reporting", so count by free instead:
		if f := metric(t, srv, "demo_pool_connections_free"); f != 0 {
			t.Fatalf("free = %v while the pool is contended, want 0 (a lease lapsed)", f)
		}
		time.Sleep(25 * time.Millisecond)
	}
	other.stop() // 18 connections come back
	eventually(t, "reporting reaches exactly 5", func() bool {
		return metric(t, srv, "demo_pool_connections_free") == 15
	})
	time.Sleep(2 * shortLease)
	want(t, srv, "demo_pool_connections_free", 15) // never more than asked
	mine.stop()
	want(t, srv, "demo_pool_connections_free", 20)
}

func TestReportingTopsUpLostConnections(t *testing.T) {
	clock := newFakeClock()
	b := NewBackend(Options{PoolSize: 20, LeaseTTL: shortLease, Now: clock.Now})
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	r := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunReporting(ctx, ReportingOptions{Backend: srv.URL, Connections: 5, ID: "r", LeaseTTL: shortLease})
	})
	free := func() float64 { return metric(t, srv, "demo_pool_connections_free") }
	eventually(t, "5 held", func() bool { return free() == 15 })

	// some leases vanish: two are released behind its back
	mustStatus(t, post(t, srv, "/pool/release?holder=r"), http.StatusNoContent, "release")
	mustStatus(t, post(t, srv, "/pool/release?holder=r"), http.StatusNoContent, "release")
	eventually(t, "topped up to 5 again", func() bool { return free() == 15 })

	// all leases lapse (the backend's clock jumps): renew answers 404
	clock.Advance(time.Hour)
	eventually(t, "re-acquired after every lease lapsed", func() bool {
		return metric(t, srv, `demo_pool_connections_in_use{client="reporting"}`) == 5
	})
	time.Sleep(2 * shortLease)
	want(t, srv, "demo_pool_connections_free", 15)
	r.stop()
	want(t, srv, "demo_pool_connections_free", 20)
}

func TestReportingReleasesSurplus(t *testing.T) {
	b := NewBackend(Options{PoolSize: 20, LeaseTTL: shortLease})
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	r := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunReporting(ctx, ReportingOptions{Backend: srv.URL, Connections: 5, ID: "r", LeaseTTL: shortLease})
	})
	inUse := func() float64 { return metric(t, srv, `demo_pool_connections_in_use{client="reporting"}`) }
	eventually(t, "5 held", func() bool { return inUse() == 5 })

	// the holder gets two more leases behind its back (a grant whose answer
	// was lost, say); its renewals would keep them alive for good
	mustStatus(t, acquire(t, srv, "reporting", "r", "0s"), http.StatusOK, "extra acquire")
	mustStatus(t, acquire(t, srv, "reporting", "r", "0s"), http.StatusOK, "extra acquire")
	if got := inUse(); got != 7 {
		t.Fatalf("in use = %v after two extra grants, want 7", got)
	}
	eventually(t, "the surplus released", func() bool { return inUse() == 5 })
	time.Sleep(2 * shortLease)
	want(t, srv, `demo_pool_connections_in_use{client="reporting"}`, 5)
	r.stop()
	want(t, srv, "demo_pool_connections_free", 20)
}

func TestWorkerRetriesWhenBackendAnswers503(t *testing.T) {
	// A backend in shutdown answers 503 to blocked calls; the worker must
	// pause and retry, not spin.
	base, stop := context.WithCancel(context.Background())
	stop()
	var requests atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		NewBackend(Options{}).Handler().ServeHTTP(w, r)
	}))
	srv.Config.BaseContext = func(net.Listener) context.Context { return base }
	srv.Start()
	t.Cleanup(srv.Close)
	r := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunWorker(ctx, WorkerOptions{Backend: srv.URL, ID: "w1"})
	})
	time.Sleep(2500 * time.Millisecond)
	r.stop()
	if n := requests.Load(); n < 2 || n > 4 {
		t.Fatalf("%d requests in 2.5 s, want 2 to 4 (a pause of a second between attempts)", n)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestProducerLogsFailuresSparingly(t *testing.T) {
	var logs lockedBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	var attempts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "broken", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := RunProducer(ctx, ProducerOptions{Backend: srv.URL, Rate: 100}); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() < 20 {
		t.Fatalf("only %d attempts; the test needs many failures", attempts.Load())
	}
	if n := strings.Count(logs.String(), "enqueue failed"); n != 1 {
		t.Fatalf("%d failure lines for %d failures, want 1:\n%s", n, attempts.Load(), logs.String())
	}
}

// captureLogs sends what the roles log to a buffer for the rest of the test.
func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return logs
}

// logTime is the timestamp that starts every captured log line.
var logTime = regexp.MustCompile(`(?m)^time=\S+ `)

// crashLines is what the crasher logs when DATABASE_URL is the setting it
// misses, without the timestamps.
const crashLines = `level=INFO msg=starting
level=INFO msg="loading configuration"
level=ERROR msg="configuration is incomplete" missing=DATABASE_URL
level=ERROR msg="cannot start" err="required setting DATABASE_URL is not set"
`

func TestCrasherRunsUntilStopped(t *testing.T) {
	logs := captureLogs(t)
	r := runRoles(t, context.Background(), func(ctx context.Context) error {
		return RunCrasher(ctx, CrasherOptions{})
	})
	eventually(t, "the line that says it started", func() bool { return strings.HasSuffix(logs.String(), "\n") })
	time.Sleep(2 * crashAfter) // longer than a failing start-up takes
	if len(r.errs) != 0 {
		t.Fatal("the role returned without being stopped")
	}
	r.stop() // requires that it returned nil
	if got := logTime.ReplaceAllString(logs.String(), ""); got != "level=INFO msg=started\n" {
		t.Errorf("logged:\n%s\nwant one info line saying that it started", logs.String())
	}
}

func TestCrasherFailsAtStartup(t *testing.T) {
	// Two runs, as two restarts in a crash loop: the same lines but for the
	// timestamps.
	var runs [2]string
	for i := range runs {
		logs := captureLogs(t)
		begin := time.Now()
		err := RunCrasher(context.Background(), CrasherOptions{Fail: "DATABASE_URL"})
		if err == nil {
			t.Fatalf("run %d returned nil, want an error", i)
		}
		if d := time.Since(begin); d < crashAfter {
			t.Errorf("run %d failed after %v, want at least %v", i, d, crashAfter)
		}
		if n := len(logTime.FindAllString(logs.String(), -1)); n != 4 {
			t.Errorf("run %d logged %d timestamped lines, want 4:\n%s", i, n, logs.String())
		}
		runs[i] = logTime.ReplaceAllString(logs.String(), "")
	}
	if runs[0] != crashLines {
		t.Errorf("logged:\n%s\nwant:\n%s", runs[0], crashLines)
	}
	if runs[1] != runs[0] {
		t.Errorf("the second run logged other lines than the first:\n%s\nfirst:\n%s", runs[1], runs[0])
	}
}

func TestCrasherFailsThoughToldToStop(t *testing.T) {
	// A stop during the start-up only shortens it: the setting is missing
	// either way, and the lines are the same.
	logs := captureLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunCrasher(ctx, CrasherOptions{Fail: "DATABASE_URL"}); err == nil {
		t.Fatal("returned nil, want an error")
	}
	if got := logTime.ReplaceAllString(logs.String(), ""); got != crashLines {
		t.Errorf("logged:\n%s\nwant:\n%s", got, crashLines)
	}
}

func TestCrasherAcceptsOnlySettingNames(t *testing.T) {
	longest := "A" + strings.Repeat("B", 62) // 63 characters
	for _, name := range []string{"DATABASE_URL", "A", "S3_BUCKET", "X_", longest} {
		if !ValidSetting(name) {
			t.Errorf("ValidSetting(%q) = false, want true", name)
		}
	}
	// Empty is not a name either; RunCrasher takes it as "do not fail".
	for _, name := range []string{"", "database_url", "Database_Url", "9LIVES", "_PRIVATE", "DATABASE URL", "DATABASE-URL",
		"A=B", "DATABASE_URL\n", "\nDATABASE_URL", "ŁÓDŹ", longest + "C", "postgres://app:hunter2@db/app"} {
		if ValidSetting(name) {
			t.Errorf("ValidSetting(%q) = true, want false", name)
		}
		if name == "" {
			continue
		}
		// What is not a name is not logged, and nothing pretends to start.
		logs := captureLogs(t)
		if err := RunCrasher(context.Background(), CrasherOptions{Fail: name}); err == nil {
			t.Errorf("RunCrasher with Fail %q returned nil, want an error", name)
		}
		if logs.String() != "" {
			t.Errorf("RunCrasher with Fail %q logged:\n%s", name, logs.String())
		}
	}
}
