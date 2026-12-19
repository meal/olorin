// Package demo is a small workload for trying Olorin: a backend holding an
// in-memory message queue and a fixed-size connection pool that stands in for
// a database. Workers and jobs talk to it over HTTP; Prometheus scrapes only
// the backend. One more role, the crasher, takes no part in that: it stands
// in for a service that a bad rollout breaks.
package demo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const maxWait = 30 * time.Second

// Options configures a Backend. Zero values select the defaults.
type Options struct {
	// PoolSize is the number of connections the pool grants at once (20).
	PoolSize int
	// LeaseTTL is how long a connection or message lease lives without being
	// renewed (10 s).
	LeaseTTL time.Duration
	// MaxQueue is the number of queued messages after which enqueue is
	// refused (100000).
	MaxQueue int
	// Now is the clock for lease expiry and message ages (time.Now). Blocking
	// waits always use real time.
	Now func() time.Time
}

type message struct {
	seq        int
	id         string
	enqueuedAt time.Time
}

// busyAfterAck is how long a worker still counts as busy after an ack while
// it holds nothing, so a scrape in the moment between an ack and the next take
// does not read a saturated worker as idle.
const busyAfterAck = time.Second

// worker is a client seen on the queue. It is alive while any request carrying
// its ID (as worker or holder) is in flight or it was seen within LeaseTTL; it holds messages until it acks
// them or stops being alive.
type worker struct {
	lastSeen time.Time
	lastAck  time.Time // time of the worker's latest ack; zero before the first
	inflight int       // requests in progress that carry this worker's ID
	held     map[string]message
}

type connection struct {
	holder, client string
	expires        time.Time
}

// Backend is the queue and the pool. It is safe for concurrent use.
type Backend struct {
	opts     Options
	registry *prometheus.Registry

	enqueued, dequeued prometheus.Counter
	poolWait           prometheus.Histogram

	mu      sync.Mutex
	changed chan struct{} // closed and replaced whenever state changes
	nextSeq int
	queue   []message
	workers map[string]*worker
	pool    []connection
	// every client that ever held a connection; label cardinality is bounded
	// only by the callers, which is acceptable for the demo
	clients map[string]struct{}
}

// NewBackend returns a backend with a private metrics registry.
func NewBackend(opts Options) *Backend {
	if opts.PoolSize <= 0 {
		opts.PoolSize = 20
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = 10 * time.Second
	}
	if opts.MaxQueue <= 0 {
		opts.MaxQueue = 100000
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	b := &Backend{
		opts:    opts,
		changed: make(chan struct{}),
		workers: map[string]*worker{},
		clients: map[string]struct{}{},
		enqueued: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "demo_queue_enqueued_total", Help: "Messages enqueued."}),
		dequeued: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "demo_queue_dequeued_total", Help: "Messages delivered to workers."}),
		poolWait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "demo_pool_wait_milliseconds",
			Help:    "Time spent waiting for a pool connection.",
			Buckets: []float64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500},
		}),
	}
	b.registry = prometheus.NewRegistry()
	b.registry.MustRegister(b.enqueued, b.dequeued, b.poolWait, liveGauges{b})
	return b
}

// Handler serves the HTTP API and /metrics.
func (b *Backend) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /enqueue", b.handleEnqueue)
	mux.HandleFunc("POST /dequeue", b.handleDequeue)
	mux.HandleFunc("POST /ack", b.handleAck)
	mux.HandleFunc("POST /pool/acquire", b.handleAcquire)
	mux.HandleFunc("POST /pool/renew", b.handleRenew)
	mux.HandleFunc("POST /pool/release", b.handleRelease)
	mux.Handle("GET /metrics", promhttp.HandlerFor(b.registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// signalLocked wakes every blocked dequeue and acquire.
func (b *Backend) signalLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// expireLocked releases every lease that was not renewed within LeaseTTL and
// returns the messages of vanished workers to the front of the queue.
func (b *Backend) expireLocked(now time.Time) {
	changed := false
	kept := b.pool[:0]
	for _, c := range b.pool {
		if now.Before(c.expires) {
			kept = append(kept, c)
		} else {
			changed = true
		}
	}
	b.pool = kept

	var back []message
	for id, w := range b.workers {
		if w.inflight > 0 || now.Before(w.lastSeen.Add(b.opts.LeaseTTL)) {
			continue
		}
		for _, m := range w.held {
			back = append(back, m)
		}
		delete(b.workers, id)
		changed = true
	}
	if len(back) > 0 {
		sort.Slice(back, func(i, j int) bool { return back[i].seq < back[j].seq })
		b.queue = append(back, b.queue...)
	}
	if changed {
		b.signalLocked()
	}
}

// nextExpiryLocked is the time until the earliest lease runs out, or false.
func (b *Backend) nextExpiryLocked(now time.Time) (time.Duration, bool) {
	var next time.Time
	consider := func(t time.Time) {
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	for _, c := range b.pool {
		consider(c.expires)
	}
	for _, w := range b.workers {
		if w.inflight == 0 {
			consider(w.lastSeen.Add(b.opts.LeaseTTL))
		}
	}
	if next.IsZero() {
		return 0, false
	}
	return next.Sub(now), true
}

// touchLocked marks an existing worker alive, renewing its message lease.
func (b *Backend) touchLocked(id string, now time.Time) *worker {
	w := b.workers[id]
	if w != nil {
		w.lastSeen = now
	}
	return w
}

// await blocks until the state changes, the deadline passes (false) or the
// context ends (false). It must be called without the lock held; changed is
// the channel read under the lock together with the state that was checked.
func (b *Backend) await(ctx context.Context, changed <-chan struct{}, deadline time.Time, untilExpiry time.Duration, hasExpiry bool) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	sleep := remaining
	if hasExpiry && untilExpiry < sleep {
		// The lease clock may be fake; never spin faster than 10 ms.
		sleep = max(untilExpiry, 10*time.Millisecond)
	}
	timer := time.NewTimer(sleep)
	defer timer.Stop()
	select {
	case <-changed:
		return true
	case <-timer.C:
		return time.Now().Before(deadline)
	case <-ctx.Done():
		return false
	}
}

func (b *Backend) handleEnqueue(w http.ResponseWriter, _ *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.opts.Now()
	b.expireLocked(now)
	if len(b.queue) >= b.opts.MaxQueue {
		http.Error(w, "queue full", http.StatusTooManyRequests)
		return
	}
	b.nextSeq++
	b.queue = append(b.queue, message{seq: b.nextSeq, id: fmt.Sprintf("m%d", b.nextSeq), enqueuedAt: now})
	b.enqueued.Inc()
	b.signalLocked()
	w.WriteHeader(http.StatusNoContent)
}

func (b *Backend) handleDequeue(w http.ResponseWriter, r *http.Request) {
	id, ok := required(w, r, "worker")
	if !ok {
		return
	}
	wait, ok := waitParam(w, r)
	if !ok {
		return
	}
	deadline := time.Now().Add(wait)

	b.mu.Lock()
	defer b.mu.Unlock()
	// Expire first, so a worker whose lease already lapsed does not come back
	// with stale held messages, whichever call of it arrives first.
	b.expireLocked(b.opts.Now())
	wk := b.workers[id]
	if wk == nil {
		wk = &worker{held: map[string]message{}}
		b.workers[id] = wk
	}
	wk.inflight++
	defer func() {
		wk.inflight--
		wk.lastSeen = b.opts.Now()
	}()
	last := false
	for {
		now := b.opts.Now()
		b.expireLocked(now)
		wk.lastSeen = now
		if len(b.queue) > 0 {
			m := b.queue[0]
			b.queue = b.queue[1:]
			wk.held[m.id] = m
			b.dequeued.Inc()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": m.id})
			return
		}
		if last {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		changed := b.changed
		untilExpiry, hasExpiry := b.nextExpiryLocked(now)
		b.mu.Unlock()
		more := b.await(r.Context(), changed, deadline, untilExpiry, hasExpiry)
		b.mu.Lock()
		if !more {
			if r.Context().Err() != nil {
				// the client left or the server is shutting down; nothing
				// was granted or delivered
				http.Error(w, "request cancelled", http.StatusServiceUnavailable)
				return
			}
			last = true // look once more at the deadline before giving up
		}
	}
}

func (b *Backend) handleAck(w http.ResponseWriter, r *http.Request) {
	id, ok := required(w, r, "worker")
	if !ok {
		return
	}
	msg, ok := required(w, r, "id")
	if !ok {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.opts.Now()
	b.expireLocked(now)
	wk := b.touchLocked(id, now)
	if wk == nil {
		http.Error(w, "unknown worker", http.StatusNotFound)
		return
	}
	if _, held := wk.held[msg]; !held {
		http.Error(w, "unknown message", http.StatusNotFound)
		return
	}
	delete(wk.held, msg)
	wk.lastAck = now
	w.WriteHeader(http.StatusNoContent)
}

func (b *Backend) handleAcquire(w http.ResponseWriter, r *http.Request) {
	client, ok := required(w, r, "client")
	if !ok {
		return
	}
	holder, ok := required(w, r, "holder")
	if !ok {
		return
	}
	wait, ok := waitParam(w, r)
	if !ok {
		return
	}
	begin := time.Now()
	deadline := begin.Add(wait)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireLocked(b.opts.Now())
	if wk := b.workers[holder]; wk != nil {
		// a worker blocked here is alive for as long as it waits
		wk.inflight++
		defer func() {
			wk.inflight--
			wk.lastSeen = b.opts.Now()
		}()
	}
	last := false
	for {
		now := b.opts.Now()
		b.expireLocked(now)
		b.touchLocked(holder, now)
		if len(b.pool) < b.opts.PoolSize {
			b.pool = append(b.pool, connection{holder: holder, client: client, expires: now.Add(b.opts.LeaseTTL)})
			b.clients[client] = struct{}{}
			b.poolWait.Observe(float64(time.Since(begin)) / float64(time.Millisecond))
			w.WriteHeader(http.StatusOK)
			return
		}
		if last {
			http.Error(w, "no connection free", http.StatusConflict)
			return
		}
		changed := b.changed
		untilExpiry, hasExpiry := b.nextExpiryLocked(now)
		b.mu.Unlock()
		more := b.await(r.Context(), changed, deadline, untilExpiry, hasExpiry)
		b.mu.Lock()
		if !more {
			if r.Context().Err() != nil {
				// the client left or the server is shutting down; nothing
				// was granted or delivered
				http.Error(w, "request cancelled", http.StatusServiceUnavailable)
				return
			}
			last = true // look once more at the deadline before giving up
		}
	}
}

func (b *Backend) handleRenew(w http.ResponseWriter, r *http.Request) {
	holder, ok := required(w, r, "holder")
	if !ok {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.opts.Now()
	b.expireLocked(now)
	b.touchLocked(holder, now)
	held := 0
	for i := range b.pool {
		if b.pool[i].holder == holder {
			b.pool[i].expires = now.Add(b.opts.LeaseTTL)
			held++
		}
	}
	if held == 0 {
		http.Error(w, "unknown holder", http.StatusNotFound)
		return
	}
	// how many leases the holder has now, so it can notice lapsed ones
	w.Header().Set("X-Demo-Connections", strconv.Itoa(held))
	w.WriteHeader(http.StatusNoContent)
}

func (b *Backend) handleRelease(w http.ResponseWriter, r *http.Request) {
	holder, ok := required(w, r, "holder")
	if !ok {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.opts.Now()
	b.expireLocked(now)
	b.touchLocked(holder, now)
	for i, c := range b.pool {
		if c.holder == holder {
			b.pool = append(b.pool[:i], b.pool[i+1:]...)
			b.signalLocked()
			break
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func required(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		http.Error(w, "missing "+name, http.StatusBadRequest)
		return "", false
	}
	return v, true
}

func waitParam(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	v := r.URL.Query().Get("wait")
	if v == "" {
		return 0, true
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 || d > maxWait {
		http.Error(w, "wait must be a duration between 0 and 30s", http.StatusBadRequest)
		return 0, false
	}
	return d, true
}

// liveGauges computes the gauges from live state at every scrape.
type liveGauges struct{ b *Backend }

var (
	oldestDesc = prometheus.NewDesc("demo_queue_oldest_message_age_seconds",
		"Age of the oldest queued message; 0 for an empty queue.", nil, nil)
	busyDesc = prometheus.NewDesc("demo_worker_busy",
		"1 while the worker holds a message or acked one within the last second, 0 while idle; present for workers seen within the lease time.",
		[]string{"service", "worker"}, nil)
	freeDesc = prometheus.NewDesc("demo_pool_connections_free",
		"Pool connections not granted.", nil, nil)
	inUseDesc = prometheus.NewDesc("demo_pool_connections_in_use",
		"Pool connections granted, by client.", []string{"client"}, nil)
)

// Describe sends nothing: the collector is unchecked, since the set of
// series depends on live state.
func (liveGauges) Describe(chan<- *prometheus.Desc) {}

func (g liveGauges) Collect(ch chan<- prometheus.Metric) {
	b := g.b
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.opts.Now()
	b.expireLocked(now)

	var age float64
	if len(b.queue) > 0 {
		oldest := b.queue[0].enqueuedAt
		for _, m := range b.queue {
			if m.enqueuedAt.Before(oldest) {
				oldest = m.enqueuedAt
			}
		}
		age = max(now.Sub(oldest).Seconds(), 0)
	}
	ch <- prometheus.MustNewConstMetric(oldestDesc, prometheus.GaugeValue, age)

	for id, w := range b.workers {
		busy := 0.0
		if len(w.held) > 0 || (!w.lastAck.IsZero() && now.Before(w.lastAck.Add(busyAfterAck))) {
			busy = 1
		}
		ch <- prometheus.MustNewConstMetric(busyDesc, prometheus.GaugeValue, busy, "demo-worker", id)
	}

	ch <- prometheus.MustNewConstMetric(freeDesc, prometheus.GaugeValue, float64(b.opts.PoolSize-len(b.pool)))
	inUse := map[string]float64{}
	for c := range b.clients {
		inUse[c] = 0
	}
	for _, c := range b.pool {
		inUse[c.client]++
	}
	for c, n := range inUse {
		ch <- prometheus.MustNewConstMetric(inUseDesc, prometheus.GaugeValue, n, c)
	}
}
