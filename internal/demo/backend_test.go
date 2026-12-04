package demo

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock drives lease expiry and message ages; blocking waits use real time.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func start(t *testing.T, opts Options) (*Backend, *httptest.Server, *fakeClock) {
	t.Helper()
	clock := newFakeClock()
	opts.Now = clock.Now
	b := NewBackend(opts)
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	return b, srv, clock
}

// do reports transport errors with t.Errorf (safe from any goroutine) and
// returns status -1.
func do(t *testing.T, srv *httptest.Server, method, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, nil)
	if err != nil {
		t.Errorf("%s %s: %v", method, path, err)
		return -1, ""
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Errorf("%s %s: %v", method, path, err)
		return -1, ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("%s %s: %v", method, path, err)
		return -1, ""
	}
	return resp.StatusCode, string(body)
}

// eventually polls cond until it holds, failing after a generous deadline.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// inflight is the number of requests of worker id currently in progress on
// the server, i.e. observably blocked there.
func inflight(b *Backend, id string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if w := b.workers[id]; w != nil {
		return w.inflight
	}
	return 0
}

func post(t *testing.T, srv *httptest.Server, path string) int {
	t.Helper()
	code, _ := do(t, srv, http.MethodPost, path)
	return code
}

func mustStatus(t *testing.T, got, want int, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: status %d, want %d", what, got, want)
	}
}

// sample reads one sample from the real /metrics exposition. series is the
// full series text, e.g. `demo_pool_connections_in_use{client="worker"}`.
func sample(t *testing.T, srv *httptest.Server, series string) (float64, bool) {
	t.Helper()
	code, body := do(t, srv, http.MethodGet, "/metrics")
	mustStatus(t, code, http.StatusOK, "GET /metrics")
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, series+" ") {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, series+" ")), 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return v, true
		}
	}
	return 0, false
}

func want(t *testing.T, srv *httptest.Server, series string, expected float64) {
	t.Helper()
	got, ok := sample(t, srv, series)
	if !ok {
		t.Fatalf("series %s is absent", series)
	}
	if got != expected {
		t.Fatalf("%s = %v, want %v", series, got, expected)
	}
}

func absent(t *testing.T, srv *httptest.Server, series string) {
	t.Helper()
	if v, ok := sample(t, srv, series); ok {
		t.Fatalf("series %s = %v, want it absent", series, v)
	}
}

func dequeue(t *testing.T, srv *httptest.Server, worker, wait string) (int, string) {
	t.Helper()
	q := url.Values{"worker": {worker}}
	if wait != "" {
		q.Set("wait", wait)
	}
	code, body := do(t, srv, http.MethodPost, "/dequeue?"+q.Encode())
	if code != http.StatusOK {
		return code, ""
	}
	id := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(body), `{"id":"`), `"}`)
	if id == "" || strings.ContainsAny(id, `{}"`) {
		t.Errorf("dequeue body %q is not {\"id\":\"...\"}", body)
		return -1, ""
	}
	return code, id
}

func acquire(t *testing.T, srv *httptest.Server, client, holder, wait string) int {
	t.Helper()
	return post(t, srv, "/pool/acquire?client="+client+"&holder="+holder+"&wait="+wait)
}

func TestQueueOrderAndAge(t *testing.T) {
	_, srv, clock := start(t, Options{})
	for i := 0; i < 3; i++ {
		mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "enqueue")
		if i < 2 {
			clock.Advance(time.Second)
		}
	}
	// the first message was enqueued two seconds ago
	want(t, srv, "demo_queue_oldest_message_age_seconds", 2)

	var ids []string
	for i := 0; i < 3; i++ {
		code, id := dequeue(t, srv, "w1", "")
		mustStatus(t, code, http.StatusOK, "dequeue")
		ids = append(ids, id)
	}
	if len(ids) != 3 || ids[0] == ids[1] || ids[1] == ids[2] || ids[0] == ids[2] {
		t.Fatalf("ids %v are not three distinct messages", ids)
	}
	for _, id := range ids {
		mustStatus(t, post(t, srv, "/ack?worker=w1&id="+id), http.StatusNoContent, "ack")
	}
	want(t, srv, "demo_queue_oldest_message_age_seconds", 0)
	want(t, srv, "demo_queue_enqueued_total", 3)
	want(t, srv, "demo_queue_dequeued_total", 3)
}

func TestDequeueOrderIsFIFO(t *testing.T) {
	_, srv, _ := start(t, Options{})
	for i := 0; i < 12; i++ {
		mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "enqueue")
	}
	var got []string
	for i := 0; i < 12; i++ {
		_, id := dequeue(t, srv, "w1", "")
		got = append(got, id)
	}
	// ids carry a monotonically increasing sequence number
	seq := func(id string) int {
		n, err := strconv.Atoi(strings.TrimPrefix(id, "m"))
		if err != nil {
			t.Fatalf("id %q is not m<number>", id)
		}
		return n
	}
	for i := 1; i < len(got); i++ {
		if seq(got[i]) != seq(got[i-1])+1 {
			t.Fatalf("not FIFO: %v", got)
		}
	}
}

func TestDequeueWaits(t *testing.T) {
	b, srv, _ := start(t, Options{})

	type result struct {
		code int
		id   string
	}
	done := make(chan result, 1)
	go func() {
		code, id := dequeue(t, srv, "w1", "2s")
		done <- result{code, id}
	}()
	eventually(t, "dequeue to block", func() bool { return inflight(b, "w1") == 1 })
	mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "enqueue")
	select {
	case r := <-done:
		mustStatus(t, r.code, http.StatusOK, "waiting dequeue")
		if r.id == "" {
			t.Fatal("no id returned")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("dequeue did not wake on enqueue")
	}

	begin := time.Now()
	code, _ := dequeue(t, srv, "w1", "200ms")
	mustStatus(t, code, http.StatusNoContent, "dequeue on an empty queue")
	if time.Since(begin) < 150*time.Millisecond {
		t.Fatalf("dequeue returned after %v, before its wait", time.Since(begin))
	}
}

func TestBlockedCallsReturnOnCancel(t *testing.T) {
	b, srv, _ := start(t, Options{PoolSize: 1})
	mustStatus(t, acquire(t, srv, "worker", "w0", "0s"), http.StatusOK, "acquire")

	for _, c := range []struct{ id, path string }{
		{"d1", "/dequeue?worker=d1&wait=30s"},
		{"a1", "/pool/acquire?client=worker&holder=a1&wait=30s"},
	} {
		path := c.path
		if c.id == "a1" {
			// register the worker so its blocked acquire is observable
			code, _ := dequeue(t, srv, "a1", "")
			mustStatus(t, code, http.StatusNoContent, "register worker")
		}
		ctxDone := make(chan error, 1)
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		cancelCtx, cancel := contextWithCancel(req)
		go func() {
			resp, err := srv.Client().Do(cancelCtx)
			if err == nil {
				_ = resp.Body.Close()
			}
			ctxDone <- err
		}()
		eventually(t, path+" to block", func() bool { return inflight(b, c.id) == 1 })
		cancel()
		select {
		case err := <-ctxDone:
			if err == nil {
				t.Fatalf("%s: request completed instead of being cancelled", path)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: client did not return after cancel", path)
		}
		// the server-side handler must let go of the request too
		eventually(t, path+" to be released", func() bool { return inflight(b, c.id) == 0 })
	}
	// the server side must have let go too: no connection leaked to the
	// cancelled acquire, and srv.Close (in Cleanup) must not hang on handlers.
	want(t, srv, "demo_pool_connections_free", 0)
}

func TestQueueFull(t *testing.T) {
	_, srv, _ := start(t, Options{MaxQueue: 2})
	mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "first enqueue")
	mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "second enqueue")
	mustStatus(t, post(t, srv, "/enqueue"), http.StatusTooManyRequests, "third enqueue")
	want(t, srv, "demo_queue_enqueued_total", 2)
}

func TestPoolGrantsUpToSize(t *testing.T) {
	_, srv, _ := start(t, Options{PoolSize: 3})
	for i := 0; i < 3; i++ {
		mustStatus(t, acquire(t, srv, "worker", "w"+strconv.Itoa(i), "0s"), http.StatusOK, "acquire")
	}
	want(t, srv, "demo_pool_connections_free", 0)
	want(t, srv, `demo_pool_connections_in_use{client="worker"}`, 3)
	mustStatus(t, acquire(t, srv, "worker", "w3", "50ms"), http.StatusConflict, "fourth acquire")
	want(t, srv, "demo_pool_wait_milliseconds_count", 3)

	mustStatus(t, post(t, srv, "/pool/release?holder=w0"), http.StatusNoContent, "release")
	want(t, srv, "demo_pool_connections_free", 1)
	want(t, srv, `demo_pool_connections_in_use{client="worker"}`, 2)
}

func TestPoolWaitIsObserved(t *testing.T) {
	_, srv, _ := start(t, Options{PoolSize: 1})
	mustStatus(t, acquire(t, srv, "worker", "w1", "0s"), http.StatusOK, "first acquire")

	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(200 * time.Millisecond)
		post(t, srv, "/pool/release?holder=w1")
	}()
	mustStatus(t, acquire(t, srv, "reporting", "r1", "10s"), http.StatusOK, "blocked acquire")
	<-released

	want(t, srv, "demo_pool_wait_milliseconds_count", 2)
	sum, ok := sample(t, srv, "demo_pool_wait_milliseconds_sum")
	if !ok || sum < 150 {
		t.Fatalf("histogram sum = %v (present %v), want at least 150", sum, ok)
	}
	// every observation fits under the largest finite bucket, the slow one
	// not under the smallest
	want(t, srv, `demo_pool_wait_milliseconds_bucket{le="2500"}`, 2)
	want(t, srv, `demo_pool_wait_milliseconds_bucket{le="+Inf"}`, 2)
	if v, _ := sample(t, srv, `demo_pool_wait_milliseconds_bucket{le="1"}`); v > 1 {
		t.Fatalf("le=1 bucket holds %v observations, the slow acquire cannot be one", v)
	}
	want(t, srv, `demo_pool_connections_in_use{client="reporting"}`, 1)
	want(t, srv, `demo_pool_connections_in_use{client="worker"}`, 0)
}

func TestLeaseExpiryFreesConnection(t *testing.T) {
	_, srv, clock := start(t, Options{PoolSize: 2, LeaseTTL: 10 * time.Second})
	mustStatus(t, acquire(t, srv, "worker", "kept", "0s"), http.StatusOK, "acquire kept")
	mustStatus(t, acquire(t, srv, "worker", "lost", "0s"), http.StatusOK, "acquire lost")
	want(t, srv, "demo_pool_connections_free", 0)

	clock.Advance(6 * time.Second)
	mustStatus(t, post(t, srv, "/pool/renew?holder=kept"), http.StatusNoContent, "renew")
	clock.Advance(6 * time.Second) // 12 s since acquire, 6 s since renew

	want(t, srv, "demo_pool_connections_free", 1)
	want(t, srv, `demo_pool_connections_in_use{client="worker"}`, 1)
	mustStatus(t, post(t, srv, "/pool/renew?holder=lost"), http.StatusNotFound, "renew an expired lease")
	mustStatus(t, post(t, srv, "/pool/renew?holder=kept"), http.StatusNoContent, "renew the surviving lease")

	clock.Advance(11 * time.Second)
	want(t, srv, "demo_pool_connections_free", 2)
}

func TestExpiredLeaseWakesBlockedAcquire(t *testing.T) {
	b, srv, clock := start(t, Options{PoolSize: 1, LeaseTTL: 10 * time.Second})
	mustStatus(t, acquire(t, srv, "worker", "dead", "0s"), http.StatusOK, "acquire")
	code, _ := dequeue(t, srv, "next", "") // register the worker to observe it
	mustStatus(t, code, http.StatusNoContent, "register worker")
	done := make(chan int, 1)
	go func() { done <- acquire(t, srv, "worker", "next", "20s") }()
	eventually(t, "acquire to block", func() bool { return inflight(b, "next") == 1 })
	clock.Advance(11 * time.Second)
	// a release from another holder or any later call lets the waiter notice;
	// the lease is expired lazily on the next call
	post(t, srv, "/pool/renew?holder=nobody")
	select {
	case code := <-done:
		mustStatus(t, code, http.StatusOK, "acquire behind an expired lease")
	case <-time.After(10 * time.Second):
		t.Fatal("blocked acquire did not get the connection of an expired lease")
	}
}

func TestDeadWorkerIsNotBusy(t *testing.T) {
	_, srv, clock := start(t, Options{LeaseTTL: 10 * time.Second})
	mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "enqueue")
	code, id := dequeue(t, srv, "dead", "")
	mustStatus(t, code, http.StatusOK, "dequeue")
	want(t, srv, `demo_worker_busy{service="demo-worker",worker="dead"}`, 1)
	want(t, srv, "demo_queue_oldest_message_age_seconds", 0) // in flight, not queued

	clock.Advance(11 * time.Second)
	absent(t, srv, `demo_worker_busy{service="demo-worker",worker="dead"}`)

	code, again := dequeue(t, srv, "alive", "")
	mustStatus(t, code, http.StatusOK, "dequeue of the expired message")
	if again != id {
		t.Fatalf("redelivered %q, want the expired message %q", again, id)
	}
	// the dead worker's late ack no longer matches a held message
	mustStatus(t, post(t, srv, "/ack?worker=dead&id="+id), http.StatusNotFound, "late ack")
	mustStatus(t, post(t, srv, "/ack?worker=alive&id="+id), http.StatusNoContent, "ack")
}

func TestExpiredMessageReturnsToFront(t *testing.T) {
	_, srv, clock := start(t, Options{LeaseTTL: 10 * time.Second})
	post(t, srv, "/enqueue")
	post(t, srv, "/enqueue")
	_, first := dequeue(t, srv, "dead", "")
	clock.Advance(11 * time.Second)
	_, next := dequeue(t, srv, "alive", "")
	if next != first {
		t.Fatalf("got %q, want the expired %q before the later message", next, first)
	}
}

func TestAnyCallRenewsMessageLease(t *testing.T) {
	_, srv, clock := start(t, Options{PoolSize: 5, LeaseTTL: 10 * time.Second})
	post(t, srv, "/enqueue")
	_, id := dequeue(t, srv, "w1", "")
	for i := 0; i < 3; i++ {
		clock.Advance(6 * time.Second)
		// holder=<id> counts as the worker being alive
		mustStatus(t, acquire(t, srv, "worker", "w1", "0s"), http.StatusOK, "acquire")
		mustStatus(t, post(t, srv, "/pool/release?holder=w1"), http.StatusNoContent, "release")
	}
	want(t, srv, `demo_worker_busy{service="demo-worker",worker="w1"}`, 1)
	mustStatus(t, post(t, srv, "/ack?worker=w1&id="+id), http.StatusNoContent, "ack after 18 s")
}

func TestWorkerBusyGauge(t *testing.T) {
	b, srv, clock := start(t, Options{})
	busy := `demo_worker_busy{service="demo-worker",worker="w1"}`

	done := make(chan string, 1)
	go func() {
		_, id := dequeue(t, srv, "w1", "10s")
		done <- id
	}()
	eventually(t, "dequeue to block", func() bool { return inflight(b, "w1") == 1 })
	want(t, srv, busy, 0) // idle, waiting in dequeue

	mustStatus(t, post(t, srv, "/enqueue"), http.StatusNoContent, "enqueue")
	var id string
	select {
	case id = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("dequeue did not return")
	}
	want(t, srv, busy, 1)

	mustStatus(t, post(t, srv, "/ack?worker=w1&id="+id), http.StatusNoContent, "ack")
	code, _ := dequeue(t, srv, "w1", "")
	mustStatus(t, code, http.StatusNoContent, "dequeue on an empty queue")
	clock.Advance(busyAfterAck + time.Millisecond)
	want(t, srv, busy, 0)
}

// A worker between an ack and its next take is still counted as busy for
// busyAfterAck, so a scrape that lands in that gap does not read it as idle.
func TestWorkerBusyJustAfterAck(t *testing.T) {
	b, srv, clock := start(t, Options{LeaseTTL: 10 * time.Second})
	busy := `demo_worker_busy{service="demo-worker",worker="w1"}`
	idle := `demo_worker_busy{service="demo-worker",worker="w2"}`

	// w2 never held a message and waits in dequeue: idle.
	done := make(chan struct{})
	go func() {
		defer close(done)
		dequeue(t, srv, "w2", "1s")
	}()
	eventually(t, "w2's dequeue to block", func() bool { return inflight(b, "w2") == 1 })
	want(t, srv, idle, 0)
	<-done

	post(t, srv, "/enqueue")
	_, id := dequeue(t, srv, "w1", "")
	mustStatus(t, post(t, srv, "/ack?worker=w1&id="+id), http.StatusNoContent, "ack")
	want(t, srv, busy, 1) // nothing held, but acked just now

	clock.Advance(busyAfterAck - time.Millisecond)
	want(t, srv, busy, 1)
	clock.Advance(time.Millisecond)
	want(t, srv, busy, 0) // busyAfterAck has passed and nothing is held
}

func TestHolderOfNoWorkerIsNotAWorker(t *testing.T) {
	_, srv, _ := start(t, Options{})
	mustStatus(t, acquire(t, srv, "reporting", "report-1", "0s"), http.StatusOK, "acquire")
	absent(t, srv, `demo_worker_busy{service="demo-worker",worker="report-1"}`)
}

func TestMetricNames(t *testing.T) {
	b, srv, _ := start(t, Options{})
	// make every labelled family non-empty
	post(t, srv, "/enqueue")
	dequeue(t, srv, "w1", "")
	acquire(t, srv, "worker", "w1", "0s")

	mfs, err := b.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, mf := range mfs {
		got = append(got, mf.GetName())
	}
	sort.Strings(got)
	expected := []string{
		"demo_pool_connections_free",
		"demo_pool_connections_in_use",
		"demo_pool_wait_milliseconds",
		"demo_queue_dequeued_total",
		"demo_queue_enqueued_total",
		"demo_queue_oldest_message_age_seconds",
		"demo_worker_busy",
	}
	if strings.Join(got, ",") != strings.Join(expected, ",") {
		t.Fatalf("metric families = %v, want %v", got, expected)
	}
	_, body := do(t, srv, http.MethodGet, "/metrics")
	for _, name := range expected {
		if !strings.Contains(body, name) {
			t.Fatalf("/metrics lacks %s", name)
		}
	}
	mustStatus(t, mustGet(t, srv, "/healthz"), http.StatusOK, "healthz")
}

func mustGet(t *testing.T, srv *httptest.Server, path string) int {
	t.Helper()
	code, _ := do(t, srv, http.MethodGet, path)
	return code
}

func TestBadRequests(t *testing.T) {
	_, srv, _ := start(t, Options{})
	cases := []struct {
		method, path string
		code         int
	}{
		{http.MethodPost, "/dequeue", http.StatusBadRequest},
		{http.MethodPost, "/dequeue?worker=w1&wait=31s", http.StatusBadRequest},
		{http.MethodPost, "/dequeue?worker=w1&wait=soon", http.StatusBadRequest},
		{http.MethodPost, "/dequeue?worker=w1&wait=-1s", http.StatusBadRequest},
		{http.MethodPost, "/ack?worker=w1", http.StatusBadRequest},
		{http.MethodPost, "/ack?id=m1", http.StatusBadRequest},
		{http.MethodPost, "/ack?worker=w1&id=m1", http.StatusNotFound},
		{http.MethodPost, "/pool/acquire?holder=h", http.StatusBadRequest},
		{http.MethodPost, "/pool/acquire?client=c", http.StatusBadRequest},
		{http.MethodPost, "/pool/acquire?client=c&holder=h&wait=31s", http.StatusBadRequest},
		{http.MethodPost, "/pool/renew", http.StatusBadRequest},
		{http.MethodPost, "/pool/renew?holder=h", http.StatusNotFound},
		{http.MethodPost, "/pool/release", http.StatusBadRequest},
		{http.MethodGet, "/enqueue", http.StatusMethodNotAllowed},
		{http.MethodGet, "/dequeue?worker=w1", http.StatusMethodNotAllowed},
		{http.MethodGet, "/ack?worker=w1&id=m1", http.StatusMethodNotAllowed},
		{http.MethodGet, "/pool/acquire?client=c&holder=h", http.StatusMethodNotAllowed},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed},
	}
	for _, c := range cases {
		code, _ := do(t, srv, c.method, c.path)
		if code != c.code {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, code, c.code)
		}
	}
}

func TestDefaults(t *testing.T) {
	b := NewBackend(Options{})
	if b.opts.PoolSize != 20 || b.opts.LeaseTTL != 10*time.Second || b.opts.MaxQueue != 100000 || b.opts.Now == nil {
		t.Fatalf("defaults = %+v", b.opts)
	}
}

func contextWithCancel(req *http.Request) (*http.Request, func()) {
	ctx, cancel := context.WithCancel(req.Context())
	return req.WithContext(ctx), cancel
}

func TestAcquireBlockedPastTTLKeepsWorkerAlive(t *testing.T) {
	b, srv, clock := start(t, Options{PoolSize: 1, LeaseTTL: 10 * time.Second})
	busy := `demo_worker_busy{service="demo-worker",worker="w1"}`
	post(t, srv, "/enqueue")
	_, id := dequeue(t, srv, "w1", "")
	mustStatus(t, acquire(t, srv, "reporting", "other", "0s"), http.StatusOK, "other takes the connection")

	done := make(chan int, 1)
	go func() { done <- acquire(t, srv, "worker", "w1", "30s") }()
	eventually(t, "acquire to block", func() bool { return inflight(b, "w1") == 1 })

	// stay blocked for 24 s of lease time, keeping the other holder's lease alive
	for i := 0; i < 4; i++ {
		clock.Advance(6 * time.Second)
		mustStatus(t, post(t, srv, "/pool/renew?holder=other"), http.StatusNoContent, "renew other")
	}
	want(t, srv, busy, 1)
	code, _ := dequeue(t, srv, "x", "")
	mustStatus(t, code, http.StatusNoContent, "the held message must not be redelivered")

	mustStatus(t, post(t, srv, "/pool/release?holder=other"), http.StatusNoContent, "release")
	select {
	case code := <-done:
		mustStatus(t, code, http.StatusOK, "blocked acquire after the release")
	case <-time.After(10 * time.Second):
		t.Fatal("blocked acquire was not granted")
	}
	mustStatus(t, post(t, srv, "/ack?worker=w1&id="+id), http.StatusNoContent, "ack")
}

func TestLapsedWorkerDoesNotKeepStaleMessages(t *testing.T) {
	_, srv, clock := start(t, Options{LeaseTTL: 10 * time.Second})
	post(t, srv, "/enqueue")
	post(t, srv, "/enqueue")
	_, first := dequeue(t, srv, "w1", "")
	clock.Advance(11 * time.Second)
	// the lapsed worker's own next dequeue must see its message back in the
	// queue, in front of the later one, not skip it
	_, again := dequeue(t, srv, "w1", "")
	if again != first {
		t.Fatalf("got %q, want the requeued %q", again, first)
	}
	// and it holds exactly that one: the later message is still queued
	_, other := dequeue(t, srv, "w2", "")
	if other == first || other == "" {
		t.Fatalf("second worker got %q", other)
	}
}

func TestReleaseNeverRaisesFreeAbovePoolSize(t *testing.T) {
	_, srv, _ := start(t, Options{PoolSize: 2})
	mustStatus(t, acquire(t, srv, "worker", "w1", "0s"), http.StatusOK, "acquire")
	for i := 0; i < 2; i++ {
		mustStatus(t, post(t, srv, "/pool/release?holder=w1"), http.StatusNoContent, "release")
	}
	mustStatus(t, post(t, srv, "/pool/release?holder=nobody"), http.StatusNoContent, "release of nothing")
	want(t, srv, "demo_pool_connections_free", 2)
}

func TestRenewReportsHeldConnections(t *testing.T) {
	_, srv, _ := start(t, Options{})
	renew := func(holder string) (int, string) {
		t.Helper()
		resp, err := http.Post(srv.URL+"/pool/renew?holder="+holder, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("X-Demo-Connections")
	}
	for range 3 {
		mustStatus(t, acquire(t, srv, "reporting", "h", "0s"), http.StatusOK, "acquire")
	}
	if code, n := renew("h"); code != http.StatusNoContent || n != "3" {
		t.Fatalf("renew with 3 held: %d, X-Demo-Connections %q; want 204, 3", code, n)
	}
	mustStatus(t, post(t, srv, "/pool/release?holder=h"), http.StatusNoContent, "release")
	if code, n := renew("h"); code != http.StatusNoContent || n != "2" {
		t.Fatalf("renew with 2 held: %d, X-Demo-Connections %q; want 204, 2", code, n)
	}
	if code, n := renew("nobody"); code != http.StatusNotFound || n != "" {
		t.Fatalf("renew of an unknown holder: %d, X-Demo-Connections %q; want 404 and no header", code, n)
	}
}

func TestEndedRequestContextIsNotAGrant(t *testing.T) {
	// During shutdown the server's request contexts end while handlers are
	// blocked; the answer must not look like a grant or a message.
	for _, path := range []string{
		"/pool/acquire?client=worker&holder=w1&wait=30s", // pool is full
		"/dequeue?worker=w1&wait=30s",                    // queue is empty
	} {
		t.Run(path, func(t *testing.T) {
			base, stop := context.WithCancel(context.Background())
			defer stop()
			b := NewBackend(Options{PoolSize: 1})
			srv := httptest.NewUnstartedServer(b.Handler())
			srv.Config.BaseContext = func(net.Listener) context.Context { return base }
			srv.Start()
			t.Cleanup(srv.Close)
			mustStatus(t, acquire(t, srv, "worker", "w0", "0s"), http.StatusOK, "acquire")

			// register w1, so that its blocked acquire is observable
			code, _ := dequeue(t, srv, "w1", "")
			mustStatus(t, code, http.StatusNoContent, "register worker")

			got := make(chan int, 1)
			go func() { got <- post(t, srv, path) }()
			eventually(t, "the request to block", func() bool { return inflight(b, "w1") == 1 })
			stop()
			select {
			case code := <-got:
				mustStatus(t, code, http.StatusServiceUnavailable, path)
			case <-time.After(10 * time.Second):
				t.Fatal("the request did not return after the base context ended")
			}
			want(t, srv, "demo_pool_connections_free", 0)
		})
	}
}
