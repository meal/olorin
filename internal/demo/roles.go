package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultWork       = 200 * time.Millisecond
	defaultRate       = 20.0
	defaultConns      = 19
	retryPause        = time.Second
	failureLogEvery   = 10 * time.Second
	dequeueWait       = 5 * time.Second
	acquireWait       = 30 * time.Second
	cleanupTimeout    = 5 * time.Second
	defaultClientWait = acquireWait + 15*time.Second
	crashAfter        = 200 * time.Millisecond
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

// CrasherOptions configures RunCrasher.
type CrasherOptions struct {
	// Fail names a setting, e.g. DATABASE_URL, that the role reports as not
	// set: its start-up then fails. Empty: it starts and runs until stopped.
	Fail string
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

// reply is what the backend answered.
type reply struct {
	status int
	body   []byte
	header http.Header
}

// do posts to path and returns the answer. A transport error is retried after
// a pause until it succeeds or ctx ends, in which case ok is false.
func (c *caller) do(ctx context.Context, path string, q url.Values) (rep reply, ok bool) {
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path+"?"+q.Encode(), nil)
		if err != nil {
			slog.Error("demo: bad request", "path", path, "err", err)
			pause(ctx, retryPause)
			continue
		}
		resp, err := c.client.Do(req)
		if err == nil {
			var body []byte
			body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			_ = resp.Body.Close()
			if err == nil {
				return reply{resp.StatusCode, body, resp.Header}, true
			}
		}
		if ctx.Err() != nil {
			break
		}
		slog.Warn("demo: backend unreachable, retrying", "path", path, "err", err)
		pause(ctx, retryPause)
	}
	return reply{}, false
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
		rep, ok := c.do(ctx, "/dequeue", url.Values{"worker": {o.ID}, "wait": {dequeueWait.String()}})
		if !ok {
			break
		}
		switch rep.status {
		case http.StatusNoContent:
			continue
		case http.StatusOK:
		default:
			slog.Warn("demo: dequeue failed", "status", rep.status)
			pause(ctx, retryPause)
			continue
		}
		var msg struct{ ID string }
		if err := json.Unmarshal(rep.body, &msg); err != nil || msg.ID == "" {
			slog.Warn("demo: unreadable dequeue response", "body", string(rep.body))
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

// acquireOnce asks for one connection, waiting up to wait for it. ok is false
// when ctx ended first.
func (c *caller) acquireOnce(ctx context.Context, client, holder string, wait time.Duration) (status int, ok bool) {
	rep, ok := c.do(ctx, "/pool/acquire", url.Values{"client": {client}, "holder": {holder}, "wait": {wait.String()}})
	return rep.status, ok
}

// acquire gets one connection, waiting as long as it takes. It reports false
// when ctx ended first.
func (c *caller) acquire(ctx context.Context, client, holder string) bool {
	for {
		status, ok := c.acquireOnce(ctx, client, holder, acquireWait)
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
	var sent, refused, failed, unlogged int
	var lastLog time.Time
	defer func() {
		slog.Info("demo: producer stopped", "enqueued", sent, "refused", refused, "failed", failed)
	}()
	// Messages are due on a fixed schedule, so slow requests are caught up
	// rather than lowering the rate. The catch-up is bounded by one second of
	// messages: after a longer lag the schedule restarts from now.
	next := time.Now()
	for ctx.Err() == nil {
		rep, ok := c.do(ctx, "/enqueue", url.Values{})
		if !ok {
			break
		}
		switch rep.status {
		case http.StatusNoContent:
			sent++
		case http.StatusTooManyRequests:
			refused++
		default:
			// the first failure is logged at once, then one line per 10 s
			failed++
			unlogged++
			if lastLog.IsZero() || time.Since(lastLog) >= failureLogEvery {
				slog.Warn("demo: enqueue failed", "status", rep.status, "failures since last line", unlogged)
				lastLog, unlogged = time.Now(), 0
			}
		}
		next = next.Add(interval)
		if time.Since(next) > time.Second {
			next = time.Now()
		}
		if !pause(ctx, time.Until(next)) {
			break
		}
	}
	return nil
}

// RunReporting holds Connections pool connections as client "reporting" until
// ctx is cancelled; then it releases them. One loop does everything: every
// third of the lease time it renews, learns from the backend how many leases
// it still has (none after a restart or a lapse) and acquires the missing ones,
// each attempt waiting at most a second so that no renewal is late. It never
// holds more than Connections: a surplus the renewal reports is released. It
// returns nil.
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
	holder := url.Values{"holder": {o.ID}}
	reached := false // the backend has answered at least once
	renew := func(ctx context.Context) (held int, ok bool) {
		rep, ok := c.do(ctx, "/pool/renew", holder)
		reached = reached || ok
		if !ok || rep.status != http.StatusNoContent {
			return 0, ok // 404: no lease left
		}
		held, _ = strconv.Atoi(rep.header.Get("X-Demo-Connections"))
		return held, true
	}
	defer func() {
		if !reached {
			return // nothing can be held; do not retry an unreachable backend
		}
		// give back what the backend says it holds, which includes a grant
		// whose answer was cut short by the cancellation
		done, cancel := cleanupContext(ctx)
		defer cancel()
		held, _ := renew(done)
		for range held {
			c.do(done, "/pool/release", holder)
		}
	}()

	interval := o.LeaseTTL / 3
	attempt := min(time.Second, interval)
	var held int
	var nextRenew time.Time // zero: renew at once
	for ctx.Err() == nil {
		if !time.Now().Before(nextRenew) {
			var ok bool
			if held, ok = renew(ctx); !ok {
				return nil
			}
			nextRenew = time.Now().Add(interval)
			// a surplus (a grant whose answer was lost) is given back, one
			// lease per release
			for ; held > o.Connections && ctx.Err() == nil; held-- {
				if _, ok := c.do(ctx, "/pool/release", holder); !ok {
					return nil
				}
			}
		}
		if held >= o.Connections {
			pause(ctx, time.Until(nextRenew))
			continue
		}
		status, ok := c.acquireOnce(ctx, "reporting", o.ID, min(attempt, max(time.Until(nextRenew), time.Millisecond)))
		if !ok {
			return nil
		}
		switch status {
		case http.StatusOK:
			held++
		case http.StatusConflict: // none free yet
		default:
			slog.Warn("demo: acquire failed", "status", status)
			pause(ctx, min(retryPause, time.Until(nextRenew)))
		}
	}
	return nil
}

// settingName is what a setting may be called: an environment variable's
// usual name, short enough for a log line.
var settingName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,62}$`)

// ValidSetting reports whether name can be CrasherOptions.Fail: an upper-case
// letter followed by at most 62 upper-case letters, digits and underscores.
func ValidSetting(name string) bool {
	return settingName.MatchString(name)
}

// RunCrasher stands in for a service that a bad rollout breaks. It talks to
// nothing. With no Fail it logs that it started and returns nil when ctx is
// cancelled. With Fail it logs a start-up that fails after 200 ms because
// that setting is not set, and returns an error:
//
//	INFO starting
//	INFO loading configuration
//	ERROR configuration is incomplete missing=DATABASE_URL
//	ERROR cannot start err="required setting DATABASE_URL is not set"
//
// Only the timestamps differ from one run to the next, so the restarts of a
// crash loop log the same lines. A cancelled ctx shortens the 200 ms and
// changes nothing else. A Fail that is not a ValidSetting is an error, and is
// not logged.
func RunCrasher(ctx context.Context, o CrasherOptions) error {
	if o.Fail == "" {
		slog.Info("started")
		<-ctx.Done()
		return nil
	}
	if !ValidSetting(o.Fail) {
		return errors.New("demo: crasher can only fail on a setting's name")
	}
	slog.Info("starting")
	slog.Info("loading configuration")
	pause(ctx, crashAfter)
	err := fmt.Errorf("required setting %s is not set", o.Fail)
	slog.Error("configuration is incomplete", "missing", o.Fail)
	slog.Error("cannot start", "err", err)
	return err
}
