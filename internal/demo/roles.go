package demo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultWork       = 200 * time.Millisecond
	defaultRate       = 20.0
	defaultConns      = 19
	retryPause        = time.Second
	dequeueWait       = 5 * time.Second
	acquireWait       = 30 * time.Second
	cleanupTimeout    = 5 * time.Second
	defaultClientWait = acquireWait + 15*time.Second
)

// WorkerOptions configures RunWorker.
type WorkerOptions struct {
	// Backend is the base URL of the backend, e.g. http://backend:8080.
	Backend string
	// ID names the worker; it is also the holder of its pool connection.
	ID string
	// Work is how long a message is processed while holding a connection
	// (200 ms).
	Work time.Duration
	// LeaseTTL is the backend's lease time, used to renew the connection
	// while working (10 s). Clients cannot change the backend's value.
	LeaseTTL time.Duration
	// Client is the HTTP client (one that outlasts the 30 s acquire wait).
	Client *http.Client
}

// ProducerOptions configures RunProducer.
type ProducerOptions struct {
	Backend string
	// Rate is the number of messages enqueued per second (20).
	Rate   float64
	Client *http.Client
}

// ReportingOptions configures RunReporting.
type ReportingOptions struct {
	Backend string
	// Connections is how many pool connections are held (19).
	Connections int
	// ID is the holder of the connections ("reporting").
	ID string
	// LeaseTTL is the backend's lease time (10 s); connections are renewed
	// every third of it.
	LeaseTTL time.Duration
	Client   *http.Client
}

// caller sends requests to the backend, retrying transport errors.
type caller struct {
	base   string
	client *http.Client
}

func newCaller(backend string, c *http.Client) *caller {
	if c == nil {
		c = &http.Client{Timeout: defaultClientWait}
	}
	return &caller{base: strings.TrimRight(backend, "/"), client: c}
}

// do posts to path and returns the status and body. A transport error is
// retried after a pause until it succeeds or ctx ends, in which case ok is
// false.
func (c *caller) do(ctx context.Context, path string, q url.Values) (status int, body []byte, ok bool) {
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path+"?"+q.Encode(), nil)
		if err != nil {
			slog.Error("demo: bad request", "path", path, "err", err)
			pause(ctx, retryPause)
			continue
		}
		resp, err := c.client.Do(req)
		if err == nil {
			body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			_ = resp.Body.Close()
			if err == nil {
				return resp.StatusCode, body, true
			}
		}
		if ctx.Err() != nil {
			break
		}
		slog.Warn("demo: backend unreachable, retrying", "path", path, "err", err)
		pause(ctx, retryPause)
	}
	return 0, nil, false
}

// pause sleeps for d and reports whether the context is still live.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// cleanupContext outlives ctx for a few seconds, so a stopping client can
// still give back its connections and acknowledge its message instead of
// leaving them for the lease to reclaim.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// RunWorker takes messages from the queue one at a time: for each it acquires
// a pool connection as client "worker", holds it for Work (renewing it while
// it sleeps), releases it and acknowledges the message. It returns nil when
// ctx is cancelled.
func RunWorker(ctx context.Context, o WorkerOptions) error {
	if o.ID == "" {
		return errors.New("demo: worker needs an ID")
	}
	if o.Work <= 0 {
		o.Work = defaultWork
	}
	if o.LeaseTTL <= 0 {
		o.LeaseTTL = 10 * time.Second
	}
	c := newCaller(o.Backend, o.Client)
	for ctx.Err() == nil {
		status, body, ok := c.do(ctx, "/dequeue", url.Values{"worker": {o.ID}, "wait": {dequeueWait.String()}})
		if !ok {
			break
		}
		switch status {
		case http.StatusNoContent:
			continue
		case http.StatusOK:
		default:
			slog.Warn("demo: dequeue failed", "status", status)
			pause(ctx, retryPause)
			continue
		}
		var msg struct{ ID string }
		if err := json.Unmarshal(body, &msg); err != nil || msg.ID == "" {
			slog.Warn("demo: unreadable dequeue response", "body", string(body))
			pause(ctx, retryPause)
			continue
		}
		c.process(ctx, o, msg.ID)
	}
	return nil
}

// process handles one message: connection, work, release, ack.
func (c *caller) process(ctx context.Context, o WorkerOptions, msgID string) {
	if !c.acquire(ctx, "worker", o.ID) {
		return // cancelled; the backend returns the message after its lease
	}
	c.hold(ctx, o.ID, o.Work, o.LeaseTTL/3)
	done, cancel := cleanupContext(ctx)
	defer cancel()
	c.do(done, "/pool/release", url.Values{"holder": {o.ID}})
	c.do(done, "/ack", url.Values{"worker": {o.ID}, "id": {msgID}})
}

// acquire gets one connection, waiting as long as it takes. It reports false
// when ctx ended first.
func (c *caller) acquire(ctx context.Context, client, holder string) bool {
	q := url.Values{"client": {client}, "holder": {holder}, "wait": {acquireWait.String()}}
	for {
		status, _, ok := c.do(ctx, "/pool/acquire", q)
		if !ok {
			return false
		}
		switch status {
		case http.StatusOK:
			return true
		case http.StatusConflict: // still none free; ask again
		default:
			slog.Warn("demo: acquire failed", "status", status)
			if !pause(ctx, retryPause) {
				return false
			}
		}
	}
}

// hold sleeps for d, renewing the holder's connections every interval.
func (c *caller) hold(ctx context.Context, holder string, d, interval time.Duration) {
	end := time.Now().Add(d)
	for {
		remaining := time.Until(end)
		if remaining <= 0 {
			return
		}
		if !pause(ctx, min(remaining, interval)) {
			return
		}
		if time.Until(end) > 0 {
			c.do(ctx, "/pool/renew", url.Values{"holder": {holder}})
		}
	}
}

// RunProducer enqueues Rate messages per second until ctx is cancelled. A
// full queue (429) is counted and skipped. It returns nil.
func RunProducer(ctx context.Context, o ProducerOptions) error {
	if o.Rate <= 0 {
		o.Rate = defaultRate
	}
	c := newCaller(o.Backend, o.Client)
	interval := time.Duration(float64(time.Second) / o.Rate)
	var sent, refused int
	defer func() { slog.Info("demo: producer stopped", "enqueued", sent, "refused", refused) }()
	// Messages are due on a fixed schedule, so slow requests are caught up
	// rather than lowering the rate.
	next := time.Now()
	for ctx.Err() == nil {
		status, _, ok := c.do(ctx, "/enqueue", url.Values{})
		if !ok {
			break
		}
		switch status {
		case http.StatusNoContent:
			sent++
		case http.StatusTooManyRequests:
			refused++
		default:
			slog.Warn("demo: enqueue failed", "status", status)
		}
		next = next.Add(interval)
		if late := time.Since(next); late > time.Second {
			next = time.Now() // after an outage, do not burst to catch up
		}
		if !pause(ctx, time.Until(next)) {
			break
		}
	}
	return nil
}

// RunReporting holds Connections pool connections as client "reporting",
// renewing them every third of the lease time, until ctx is cancelled; then
// it releases them. It returns nil.
func RunReporting(ctx context.Context, o ReportingOptions) error {
	if o.Connections <= 0 {
		o.Connections = defaultConns
	}
	if o.ID == "" {
		o.ID = "reporting"
	}
	if o.LeaseTTL <= 0 {
		o.LeaseTTL = 10 * time.Second
	}
	c := newCaller(o.Backend, o.Client)
	held := 0
	defer func() {
		done, cancel := cleanupContext(ctx)
		defer cancel()
		for range held {
			c.do(done, "/pool/release", url.Values{"holder": {o.ID}})
		}
	}()
	for ctx.Err() == nil {
		for held < o.Connections {
			// one connection at a time, so held is exact if ctx ends midway
			if !c.acquire(ctx, "reporting", o.ID) {
				return nil
			}
			held++
		}
		if !pause(ctx, o.LeaseTTL/3) {
			return nil
		}
		status, _, ok := c.do(ctx, "/pool/renew", url.Values{"holder": {o.ID}})
		if !ok {
			return nil
		}
		if status == http.StatusNotFound {
			// every lease lapsed, e.g. the backend restarted: start over
			slog.Warn("demo: reporting connections were lost, acquiring again")
			held = 0
		}
	}
	return nil
}
