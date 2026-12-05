package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/slack/fake"
	"github.com/meal/olorin/internal/testenv"
)

// clockStart is a minute after the fixtures' investigations completed.
var clockStart = time.Date(2026, 1, 15, 10, 7, 0, 0, time.UTC)

// testClock is the reconciler's clock: Wait advances it instead of sleeping.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *testClock) Wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.Advance(d)
	return nil
}

// call is one API call the fake answered, at the test clock's time.
type call struct {
	method string
	at     time.Time
	ok     bool
}

// answer records the status and body the fake wrote.
type answer struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *answer) WriteHeader(s int) { w.status = s; w.ResponseWriter.WriteHeader(s) }
func (w *answer) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body.Write(b)
	return w.ResponseWriter.Write(b)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type deadlineSeen struct {
	left time.Duration
	ok   bool
}

// rig is one namespace of an API server, a fake Slack and a test clock.
type rig struct {
	t     *testing.T
	c     client.Client // uncached
	w     client.WithWatch
	ns    string
	fake  *fake.Server
	api   *Client
	clock *testClock
	know  *investigate.Knowledge
	cfg   *config.Config

	mu     sync.Mutex
	calls  []call
	onCall func() // run as a call arrives, before the fake answers it
	// onAnswer is run once the client has received a call's whole answer,
	// before slack-go reads it.
	onAnswer func()
	// deadlines holds, for each request the client sent, the real time
	// left before its context's deadline.
	deadlines []deadlineSeen
	logs      map[string][]string // log lines by the incident reconciled
}

func newRig(t *testing.T) *rig {
	t.Helper()
	_, cfg, c := testenv.Start(t)
	return rigOn(t, cfg, c)
}

// rigOn serves a fake Slack and uses a new namespace of the API server of c.
func rigOn(t *testing.T, cfg *rest.Config, c client.Client) *rig {
	t.Helper()
	w, err := client.NewWithWatch(cfg, client.Options{Scheme: c.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{
		t: t, c: c, w: w, ns: testenv.Namespace(t, c), fake: fake.New(testToken, testChannel),
		clock: &testClock{t: clockStart}, know: knowledge(t), logs: map[string][]string{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		hook := r.onCall
		r.mu.Unlock()
		if hook != nil {
			hook()
		}
		a := &answer{ResponseWriter: w}
		r.fake.ServeHTTP(a, req)
		var body struct {
			OK bool `json:"ok"`
		}
		ok := a.status == http.StatusOK && json.Unmarshal(a.body.Bytes(), &body) == nil && body.OK
		r.mu.Lock()
		r.calls = append(r.calls, call{method: strings.TrimPrefix(req.URL.Path, "/"), at: r.clock.Now(), ok: ok})
		r.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	tokens := tokenFile(t, testToken+"\n")
	transport := srv.Client().Transport
	r.api = &Client{APIURL: srv.URL, TokenFile: tokens, HTTP: &http.Client{
		Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			deadline, ok := req.Context().Deadline()
			r.mu.Lock()
			r.deadlines = append(r.deadlines, deadlineSeen{left: time.Until(deadline), ok: ok})
			hook := r.onAnswer
			r.mu.Unlock()
			resp, err := transport.RoundTrip(req)
			if err != nil || hook == nil {
				return resp, err
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return nil, err
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			hook()
			return resp, nil
		}),
	}}
	r.cfg = &config.Config{Slack: &config.Slack{Channel: testChannel, TokenFile: tokens, APIURL: srv.URL}}
	return r
}

// reconciler is a new process's Reconciler using c as its cache.
func (r *rig) reconciler(c client.Client) *Reconciler {
	return &Reconciler{
		Client: c, APIReader: r.c, Config: r.cfg, Knowledge: r.know, Slack: r.api,
		Now: r.clock.Now, Wait: r.clock.Wait, Metrics: NewMetrics(prometheus.NewRegistry()),
	}
}

// reconcile runs one reconcile of the named incident and keeps its log lines.
func (r *rig) reconcile(rec *Reconciler, name string) (ctrl.Result, error) {
	r.t.Helper()
	return r.reconcileCtx(context.Background(), rec, name)
}

func (r *rig) reconcileCtx(ctx context.Context, rec *Reconciler, name string) (ctrl.Result, error) {
	r.t.Helper()
	log := funcr.New(func(prefix, args string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.logs[name] = append(r.logs[name], prefix+" "+args)
	}, funcr.Options{})
	ctx = logr.NewContext(ctx, log)
	return rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: r.ns, Name: name}})
}

// deliver reconciles the named incident and expects no error and no requeue.
func (r *rig) deliver(rec *Reconciler, name string) {
	r.t.Helper()
	res, err := r.reconcile(rec, name)
	if err != nil || res.RequeueAfter != 0 {
		r.t.Fatalf("reconcile %s = %+v, %v; want no requeue and no error", name, res, err)
	}
}

func (r *rig) refusals(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.logs[name] {
		if strings.Contains(l, "delivery refused") {
			n++
		}
	}
	return n
}

func (r *rig) sent() []call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// create stores inc, status included, under its name in the rig's namespace.
func (r *rig) create(inc *v1alpha1.Incident) {
	r.t.Helper()
	inc = inc.DeepCopy()
	inc.Namespace, inc.ResourceVersion, inc.UID = r.ns, "", ""
	received := metav1.NewTime(clockStart.Add(-2 * time.Minute))
	inc.Spec.FirstReceivedAt, inc.Spec.LastReceivedAt = received, received
	status := inc.Status
	if err := r.c.Create(context.Background(), inc); err != nil {
		r.t.Fatalf("create %s: %v", inc.Name, err)
	}
	inc.Status = status
	if err := r.c.Status().Update(context.Background(), inc); err != nil {
		r.t.Fatalf("write status of %s: %v", inc.Name, err)
	}
}

func (r *rig) get(name string) *v1alpha1.Incident {
	r.t.Helper()
	var inc v1alpha1.Incident
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: r.ns, Name: name}, &inc); err != nil {
		r.t.Fatal(err)
	}
	return &inc
}

// change applies mutate to the stored incident, spec and status.
func (r *rig) change(name string, mutate func(*v1alpha1.Incident)) {
	r.t.Helper()
	inc := r.get(name)
	mutate(inc)
	status := inc.Status
	if err := r.c.Update(context.Background(), inc); err != nil {
		r.t.Fatalf("update %s: %v", name, err)
	}
	inc.Status = status
	if err := r.c.Status().Update(context.Background(), inc); err != nil {
		r.t.Fatalf("update status of %s: %v", name, err)
	}
}

// advised is scenario B with its assessment, firing.
func (r *rig) advised(name string) *v1alpha1.Incident {
	inc := loadIncident(r.t, "advised-b", r.know)
	inc.Name = name
	return inc
}

// unadvised is scenario B before its assessment arrived; the assessment is
// returned for a later write.
func (r *rig) unadvised(name string) (*v1alpha1.Incident, *v1alpha1.Advice) {
	inc := r.advised(name)
	adv := inc.Status.Investigation.Advice
	inc.Status.Investigation.Advice = nil
	return inc, adv
}

// messageFor returns the fake's message of the stored incident, which must
// be Delivered with a ts of the fake.
func (r *rig) messageFor(name string) fake.Message {
	r.t.Helper()
	d := r.get(name).Status.Delivery
	if d == nil || d.TS == "" || d.State != v1alpha1.DeliveryDelivered {
		r.t.Fatalf("delivery of %s = %+v, want Delivered with a ts", name, d)
	}
	for _, m := range r.fake.Messages() {
		if m.TS == d.TS {
			return m
		}
	}
	r.t.Fatalf("the fake holds no message %s of %s", d.TS, name)
	return fake.Message{}
}

// control posts a fresh incident: proof the reconciler and the fake were
// live while a case before it made no call.
func (r *rig) control(rec *Reconciler, name string) {
	r.t.Helper()
	before := r.fake.Calls()
	r.create(r.advised(name))
	r.deliver(rec, name)
	if got := r.fake.Calls() - before; got != 1 {
		r.t.Fatalf("control incident %s made %d calls, want 1", name, got)
	}
	r.messageFor(name)
}

func (r *rig) wantCalls(n int) {
	r.t.Helper()
	if got := r.fake.Calls(); got != n {
		r.t.Fatalf("the fake saw %d calls, want %d: %+v", got, n, r.sent())
	}
}

// wantDelivered checks the stored record of a delivery that succeeded with
// the message of the incident as it is stored now.
func (r *rig) wantDelivered(name string) *v1alpha1.Delivery {
	r.t.Helper()
	inc := r.get(name)
	d := inc.Status.Delivery
	if d == nil {
		r.t.Fatalf("%s has no delivery", name)
	}
	if d.State != v1alpha1.DeliveryDelivered || d.ErrorClass != "" || d.Attempts != 0 || d.Channel != testChannel {
		r.t.Errorf("delivery of %s = %+v, want Delivered to %s without error or attempts", name, d, testChannel)
	}
	if want := render(r.t, inc, r.know).Hash(); d.Hash != want {
		r.t.Errorf("hash of %s = %s, want %s", name, d.Hash, want)
	}
	if d.DeliveredAt == nil {
		r.t.Errorf("%s has no deliveredAt", name)
	}
	r.messageFor(name)
	return d
}

func resolve(inc *v1alpha1.Incident) { resolvedAt(inc, time.Date(2026, 1, 15, 10, 42, 0, 0, time.UTC)) }

// headerOf returns the text of a fake message's header block.
func headerOf(t *testing.T, m fake.Message) string {
	t.Helper()
	var blocks []struct {
		Type string `json:"type"`
		Text struct {
			Text string `json:"text"`
		} `json:"text"`
	}
	if err := json.Unmarshal(m.Blocks, &blocks); err != nil || len(blocks) == 0 || blocks[0].Type != "header" {
		t.Fatalf("blocks %s: %v", m.Blocks, err)
	}
	return blocks[0].Text.Text
}

func TestDeliverPostsOnce(t *testing.T) {
	r := newRig(t)
	rec := r.reconciler(r.c)
	r.create(r.advised("inc-b"))

	r.deliver(rec, "inc-b")
	r.wantCalls(1)
	d := r.wantDelivered("inc-b")
	if !d.DeliveredAt.Time.Equal(clockStart) {
		t.Errorf("deliveredAt = %v, want %v", d.DeliveredAt, clockStart)
	}
	if msgs := r.fake.Messages(); len(msgs) != 1 || msgs[0].TS != d.TS {
		t.Fatalf("messages = %+v, want one with ts %s", msgs, d.TS)
	}

	for range 3 {
		r.deliver(rec, "inc-b")
	}
	r.change("inc-b", func(inc *v1alpha1.Incident) {
		inc.Spec.LastReceivedAt = metav1.NewTime(clockStart.Add(30 * time.Second))
	})
	r.clock.Advance(time.Minute)
	r.deliver(rec, "inc-b")
	r.wantCalls(1)
	if m := r.fake.Messages()[0]; m.Edits != 0 {
		t.Errorf("edits = %d, want 0", m.Edits)
	}
	if got := testutil.ToFloat64(rec.Metrics.posts); got != 1 {
		t.Errorf("posts counted = %v, want 1", got)
	}
}

func TestDeliverEditsOnAdvice(t *testing.T) {
	r := newRig(t)
	rec := r.reconciler(r.c)
	inc, adv := r.unadvised("inc-b")
	r.create(inc)
	r.deliver(rec, "inc-b")
	before := r.wantDelivered("inc-b")
	if strings.Contains(string(r.messageFor("inc-b").Blocks), adv.Hypotheses[0].Text) {
		t.Fatal("test setup: the model's sentence is shown before the assessment")
	}

	r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
	r.deliver(rec, "inc-b")
	r.wantCalls(2)
	after := r.wantDelivered("inc-b")
	if after.TS != before.TS || after.Hash == before.Hash {
		t.Errorf("delivery after the assessment = %+v, before %+v; want the same ts and a new hash", after, before)
	}
	m := r.messageFor("inc-b")
	if m.Edits != 1 || len(r.fake.Messages()) != 1 {
		t.Errorf("edits = %d, messages = %d; want 1 and 1", m.Edits, len(r.fake.Messages()))
	}
	if !strings.Contains(string(m.Blocks), adv.Hypotheses[0].Text) {
		t.Errorf("the edited message lacks the model's sentence:\n%s", m.Blocks)
	}
	r.deliver(rec, "inc-b")
	r.wantCalls(2)
	if got := testutil.ToFloat64(rec.Metrics.edits); got != 1 {
		t.Errorf("edits counted = %v, want 1", got)
	}
}

// changedKnowledge is the test knowledge with the playbook's revision
// changed, as after an edit of the playbook on disk.
func changedKnowledge(t *testing.T) *investigate.Knowledge {
	t.Helper()
	k := knowledge(t)
	pb := *k.Playbooks[0]
	pb.Revision = "sha256:changed"
	k.Playbooks[0] = &pb
	return k
}

func TestDeliverCloses(t *testing.T) {
	t.Run("resolved", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		inc, adv := r.unadvised("inc-r")
		r.create(inc)
		r.deliver(rec, "inc-r")

		r.change("inc-r", resolve)
		r.deliver(rec, "inc-r")
		r.wantCalls(3)
		d := r.wantDelivered("inc-r")
		if !d.Closed {
			t.Error("delivery not closed")
		}
		m := r.messageFor("inc-r")
		if m.Edits != 1 || !slices.Equal(m.Replies, []string{"Resolved at 10:42 UTC."}) {
			t.Errorf("edits = %d, replies = %q; want 1 and the resolution", m.Edits, m.Replies)
		}
		if h := headerOf(t, m); !strings.HasPrefix(h, "✅ Resolved") {
			t.Errorf("header = %q", h)
		}
		if got := testutil.ToFloat64(rec.Metrics.closes); got != 1 {
			t.Errorf("closes counted = %v, want 1", got)
		}

		// A knowledge change: the message would change if it were rendered.
		changed := r.reconciler(r.c)
		changed.Knowledge = changedKnowledge(t)
		if b, err := investigate.Brief(r.get("inc-r"), changed.Knowledge); err != nil || Render(r.get("inc-r"), b).Hash() == d.Hash {
			t.Fatalf("test setup: the changed knowledge does not change the message (%v)", err)
		}
		r.deliver(changed, "inc-r")
		// A late assessment.
		r.change("inc-r", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
		r.clock.Advance(10 * time.Minute)
		r.deliver(rec, "inc-r")
		r.wantCalls(3)
		r.control(rec, "control")
	})

	t.Run("superseded, then resolved", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.create(r.advised("inc-s"))
		r.deliver(rec, "inc-s")

		r.change("inc-s", func(inc *v1alpha1.Incident) { superseded(inc) })
		r.deliver(rec, "inc-s")
		r.wantCalls(3)
		if d := r.wantDelivered("inc-s"); !d.Closed {
			t.Error("delivery not closed")
		}
		m := r.messageFor("inc-s")
		if m.Edits != 1 || !slices.Equal(m.Replies, []string{"Superseded by a newer episode."}) {
			t.Errorf("edits = %d, replies = %q", m.Edits, m.Replies)
		}
		if h := headerOf(t, m); !strings.HasPrefix(h, "⚪ Superseded") {
			t.Errorf("header = %q", h)
		}

		r.change("inc-s", resolve)
		r.deliver(rec, "inc-s")
		r.wantCalls(3)
		r.control(rec, "control")
	})
}

// methods lists the method and outcome of each call from the n-th on.
func (r *rig) methods(from int) []string {
	var out []string
	for _, c := range r.sent()[from:] {
		out = append(out, fmt.Sprintf("%s %v", c.method, c.ok))
	}
	return out
}

// TestDeliverCloseEditsFirst pins that a closing reply is sent only after
// an edit of the same ts succeeded in the same reconcile, so that a stored
// record changed by hand cannot make the bot reply under a message it
// cannot edit (one that is gone, or not its own).
func TestDeliverCloseEditsFirst(t *testing.T) {
	// closed is a resolved incident whose message was closed, with closed
	// then patched back to false (constructed: a hand edit of the status).
	closed := func(t *testing.T) (*rig, *Reconciler) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.create(r.advised("inc-b"))
		r.deliver(rec, "inc-b")
		r.change("inc-b", resolve)
		r.deliver(rec, "inc-b")
		r.wantCalls(3)
		r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Delivery.Closed = false })
		return r, rec
	}

	t.Run("closed patched back to false", func(t *testing.T) {
		r, rec := closed(t)
		r.deliver(rec, "inc-b")
		if got := r.methods(3); !slices.Equal(got, []string{"chat.update true", "chat.postMessage true"}) {
			t.Errorf("calls after the patch = %q, want an edit, then the reply", got)
		}
		if d := r.wantDelivered("inc-b"); !d.Closed {
			t.Errorf("delivery = %+v, want closed", d)
		}
		r.deliver(rec, "inc-b")
		r.wantCalls(5)
	})

	t.Run("closed patched back, the edit refused", func(t *testing.T) {
		r, rec := closed(t)
		// The answer Slack gives for a message the bot did not post.
		r.fake.FailNext(1, "cant_update_message")
		r.deliver(rec, "inc-b")
		if got := r.methods(3); !slices.Equal(got, []string{"chat.update false"}) {
			t.Errorf("calls after the patch = %q, want one refused edit and no reply", got)
		}
		if m := r.fake.Messages()[0]; len(m.Replies) != 1 {
			t.Errorf("replies = %q, want only the first", m.Replies)
		}
		if d := r.get("inc-b").Status.Delivery; !d.Closed || d.State != v1alpha1.DeliveryFailed || d.ErrorClass != ClassRejected {
			t.Errorf("delivery = %+v, want closed, Failed/rejected", d)
		}
		r.clock.Advance(10 * time.Minute)
		r.deliver(rec, "inc-b")
		r.wantCalls(4)
	})

	t.Run("a ts the bot did not post", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.create(r.advised("inc-b"))
		r.deliver(rec, "inc-b")
		// Constructed: the ts is pointed at a message the fake does not
		// hold, and the hash is that of the resolved message, so nothing
		// but the close is due.
		r.change("inc-b", resolve)
		r.change("inc-b", func(inc *v1alpha1.Incident) {
			inc.Status.Delivery.TS = "1733400000.999900"
			inc.Status.Delivery.Hash = render(t, inc, r.know).Hash()
		})
		r.deliver(rec, "inc-b")
		if got := r.methods(1); !slices.Equal(got, []string{"chat.update false"}) {
			t.Errorf("calls = %q, want one failed edit and no reply", got)
		}
		if d := r.get("inc-b").Status.Delivery; !d.Closed || d.ErrorClass != ClassRejected {
			t.Errorf("delivery = %+v, want closed, rejected", d)
		}
		if m := r.fake.Messages()[0]; len(m.Replies) != 0 {
			t.Errorf("replies = %q, want none", m.Replies)
		}
		r.deliver(rec, "inc-b")
		r.wantCalls(2)
	})
}

func TestDeliverSkips(t *testing.T) {
	cases := []struct {
		name  string
		setup func(r *rig) *v1alpha1.Incident
	}{
		{"no investigation", func(r *rig) *v1alpha1.Incident {
			inc := r.advised("inc-x")
			inc.Status.Investigation = nil
			return inc
		}},
		{"resolved before posting", func(r *rig) *v1alpha1.Incident {
			inc := r.advised("inc-x")
			resolve(inc)
			return inc
		}},
		{"investigation completed 61 minutes ago", func(r *rig) *v1alpha1.Incident {
			inc := r.advised("inc-x")
			inc.Status.Investigation.CompletedAt = metav1.NewTime(clockStart.Add(-61 * time.Minute))
			return inc
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			rec := r.reconciler(r.c)
			r.create(tc.setup(r))
			for range 2 {
				r.deliver(rec, "inc-x")
			}
			r.wantCalls(0)
			if d := r.get("inc-x").Status.Delivery; d != nil {
				t.Errorf("delivery = %+v, want none", d)
			}
			r.control(rec, "control")
		})
	}
}

func TestDeliverRestart(t *testing.T) {
	r := newRig(t)
	r.create(r.advised("inc-b"))
	r.deliver(r.reconciler(r.c), "inc-b")
	r.wantCalls(1)

	next := r.reconciler(r.c)
	for range 2 {
		r.deliver(next, "inc-b")
	}
	r.wantCalls(1)
	if n := len(r.fake.Messages()); n != 1 {
		t.Errorf("messages = %d, want 1", n)
	}
	r.control(next, "control")
}

// dropDelivery removes status.delivery of the named incident, as a writer
// that does not know the field does with a full status update (constructed).
func (r *rig) dropDelivery(name string) {
	r.t.Helper()
	inc := &v1alpha1.Incident{ObjectMeta: metav1.ObjectMeta{Namespace: r.ns, Name: name}}
	patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"delivery":null}}`))
	if err := r.c.Status().Patch(context.Background(), inc, patch); err != nil {
		r.t.Fatal(err)
	}
	if d := r.get(name).Status.Delivery; d != nil {
		r.t.Fatalf("test setup: delivery still stored: %+v", d)
	}
}

// TestDeliverRecordRemoved: when another writer removes status.delivery,
// the process writes back the record it last stored, without calling
// Slack, and goes on editing the same message.
func TestDeliverRecordRemoved(t *testing.T) {
	t.Run("firing", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		inc, adv := r.unadvised("inc-b")
		r.create(inc)
		r.deliver(rec, "inc-b")
		before := r.wantDelivered("inc-b")

		r.dropDelivery("inc-b")
		r.deliver(rec, "inc-b")
		r.wantCalls(1)
		if d := r.get("inc-b").Status.Delivery; !equality.Semantic.DeepEqual(d, before) {
			t.Fatalf("delivery = %+v, want the record written back: %+v", d, before)
		}

		r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
		r.deliver(rec, "inc-b")
		r.wantCalls(2)
		if d := r.wantDelivered("inc-b"); d.TS != before.TS {
			t.Errorf("ts = %s, want %s", d.TS, before.TS)
		}
		if msgs := r.fake.Messages(); len(msgs) != 1 || msgs[0].Edits != 1 {
			t.Errorf("messages = %+v, want one, edited once", msgs)
		}
	})

	t.Run("closed", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.create(r.advised("inc-b"))
		r.deliver(rec, "inc-b")
		r.change("inc-b", resolve)
		r.deliver(rec, "inc-b")
		r.wantCalls(3)
		before := r.get("inc-b").Status.Delivery

		r.dropDelivery("inc-b")
		r.deliver(rec, "inc-b")
		r.deliver(rec, "inc-b")
		r.wantCalls(3)
		if d := r.get("inc-b").Status.Delivery; !equality.Semantic.DeepEqual(d, before) || !d.Closed {
			t.Fatalf("delivery = %+v, want the closed record written back: %+v", d, before)
		}
	})

	t.Run("another record meanwhile", func(t *testing.T) {
		// Constructed: the cache shows the record removed, the API server
		// already holds another one. The server's record is kept.
		r := newRig(t)
		r.create(r.advised("inc-b"))
		stale := &staleCache{}
		rec := r.reconciler(stale.wrap(r.w))
		r.deliver(rec, "inc-b")
		r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Delivery.Attempts = 7 })
		stale.strip.Store(1)
		r.deliver(rec, "inc-b")
		if stale.served.Load() != 1 {
			t.Fatal("test setup: no stale incident was served")
		}
		if d := r.get("inc-b").Status.Delivery; d.Attempts != 7 {
			t.Errorf("delivery = %+v, want the server's record kept", d)
		}
		r.wantCalls(1)
	})
}

// staleCache serves an Incident's Get as a cache that has not seen the
// latest write, as many times as strip says: with old as its status.delivery
// (nil: none).
type staleCache struct {
	strip  atomic.Int32
	served atomic.Int32
	old    *v1alpha1.Delivery
}

func (s *staleCache) wrap(c client.WithWatch) client.Client {
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if inc, ok := obj.(*v1alpha1.Incident); ok && inc.Status.Delivery != nil && s.strip.Load() > 0 {
				s.strip.Add(-1)
				s.served.Add(1)
				inc.Status.Delivery = s.old.DeepCopy()
			}
			return nil
		},
	})
}

func TestDeliverStaleCache(t *testing.T) {
	r := newRig(t)
	r.create(r.advised("inc-b"))
	stale := &staleCache{}
	c := stale.wrap(r.w)

	t.Run("this process remembers its post", func(t *testing.T) {
		// Constructed: both the cache and the API reader return the
		// incident without the ts just stored.
		rec := r.reconciler(c)
		rec.APIReader = c
		r.deliver(rec, "inc-b")
		r.wantCalls(1)
		stale.strip.Store(2)
		r.deliver(rec, "inc-b")
		if stale.served.Load() == 0 {
			t.Fatal("test setup: no stale incident was served")
		}
		r.wantCalls(1)
	})

	t.Run("a new process reads the API server", func(t *testing.T) {
		// Constructed: the cache returns the incident without its ts once.
		stale.strip.Store(1)
		stale.served.Store(0)
		rec := r.reconciler(c)
		r.deliver(rec, "inc-b")
		if stale.served.Load() != 1 {
			t.Fatal("test setup: no stale incident was served")
		}
		r.wantCalls(1)
	})
	if n := len(r.fake.Messages()); n != 1 {
		t.Errorf("messages = %d, want 1", n)
	}
}

func TestDeliverStaleCacheAfterClose(t *testing.T) {
	r := newRig(t)
	rec := r.reconciler(r.c)
	r.create(r.advised("inc-b"))
	r.deliver(rec, "inc-b")
	open := r.get("inc-b").Status.Delivery
	r.change("inc-b", resolve)
	r.deliver(rec, "inc-b")
	r.wantCalls(3)

	// Constructed: the cache shows the incident resolved but its message
	// still open, once.
	stale := &staleCache{old: open}
	stale.strip.Store(1)
	rec.Client = stale.wrap(r.w)
	r.deliver(rec, "inc-b")
	if stale.served.Load() != 1 {
		t.Fatal("test setup: no stale incident was served")
	}
	r.wantCalls(3)
	if m := r.messageFor("inc-b"); m.Edits != 1 || len(m.Replies) != 1 {
		t.Errorf("edits = %d, replies = %q; want 1 and 1", m.Edits, m.Replies)
	}
	if d := r.get("inc-b").Status.Delivery; !d.Closed {
		t.Errorf("delivery = %+v, want closed", d)
	}
}

// statusPatches records status patches and fails one when failNext is set.
type statusPatches struct {
	mu      sync.Mutex
	patches [][]byte
	dryRuns int
	// failNext makes the next status write that is not a dry run fail.
	failNext bool
}

func (s *statusPatches) wrap(c client.WithWatch) client.Client {
	return interceptor.NewClient(c, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			o := &client.SubResourcePatchOptions{}
			o.ApplyOptions(opts)
			s.mu.Lock()
			if len(o.DryRun) > 0 {
				s.dryRuns++
				s.mu.Unlock()
				return c.SubResource(sub).Patch(ctx, obj, p, opts...)
			}
			data, err := p.Data(obj)
			if err != nil {
				s.mu.Unlock()
				return err
			}
			s.patches = append(s.patches, data)
			fail := s.failNext
			s.failNext = false
			s.mu.Unlock()
			if fail {
				// Constructed: the API server refuses the first write.
				return apierrors.NewServiceUnavailable("injected")
			}
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
	})
}

func TestDeliverWriteRetried(t *testing.T) {
	r := newRig(t)
	r.create(r.advised("inc-b"))
	sp := &statusPatches{failNext: true}
	rec := r.reconciler(sp.wrap(r.w))

	if _, err := r.reconcile(rec, "inc-b"); err == nil {
		t.Fatal("reconcile succeeded although the status write failed")
	}
	r.wantCalls(1)
	if d := r.get("inc-b").Status.Delivery; d != nil {
		t.Fatalf("test setup: delivery stored = %+v", d)
	}
	r.deliver(rec, "inc-b")
	r.wantCalls(1)
	d := r.wantDelivered("inc-b")

	sp.mu.Lock()
	defer sp.mu.Unlock()
	if len(sp.patches) != 2 || string(sp.patches[0]) != string(sp.patches[1]) {
		t.Fatalf("status patches = %q, want the same one twice", sp.patches)
	}
	var patch map[string]map[string]json.RawMessage
	if err := json.Unmarshal(sp.patches[1], &patch); err != nil {
		t.Fatal(err)
	}
	if len(patch) != 1 || len(patch["status"]) != 1 || patch["status"]["delivery"] == nil {
		t.Errorf("patch %s touches more than status.delivery", sp.patches[1])
	}
	if !strings.Contains(string(sp.patches[1]), d.TS) {
		t.Errorf("patch %s lacks the ts %s", sp.patches[1], d.TS)
	}
}

// chartCRD is the chart's Incident CRD.
func chartCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "charts", "olorin", "crds", "olorin.meal.github.io_incidents.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(b, &crd); err != nil {
		t.Fatal(err)
	}
	return &crd
}

// stage3CRD is the chart's Incident CRD without status.delivery: what a
// cluster still has when the CRD was not applied on upgrade.
func stage3CRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := chartCRD(t)
	for i := range crd.Spec.Versions {
		status := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"]
		if _, ok := status.Properties["delivery"]; !ok {
			t.Fatal("test setup: the generated CRD has no status.delivery")
		}
		delete(status.Properties, "delivery")
		crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"] = status
	}
	return crd
}

// envWithCRD starts an API server of its own with crd as the Incident CRD.
// The shared server cannot be used: replacing its CRD would change what every
// other test sees.
func envWithCRD(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) (*rest.Config, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run `make test-envtest` to run tests that need an API server")
	}
	// Never an existing cluster, whatever USE_EXISTING_CLUSTER says: this
	// would replace a real cluster's Incident CRD.
	local := false
	env := &envtest.Environment{
		CRDs:               []*apiextensionsv1.CustomResourceDefinition{crd},
		UseExistingCluster: &local,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme, apiextensionsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return cfg, c
}

func TestDeliverOldCRD(t *testing.T) {
	cfg, c := envWithCRD(t, stage3CRD(t))
	r := rigOn(t, cfg, c)
	r.create(r.advised("inc-b"))
	stored := r.get("inc-b").ResourceVersion
	sp := &statusPatches{}
	cache := sp.wrap(r.w)
	probes := func() int {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		return sp.dryRuns
	}

	rec := r.reconciler(cache)
	for i := range 3 {
		if _, err := r.reconcile(rec, "inc-b"); !errors.Is(err, ErrOldCRD) {
			t.Fatalf("reconcile %d: err = %v, want ErrOldCRD", i+1, err)
		}
	}
	if got := probes(); got != 1 {
		t.Errorf("probes = %d, want 1 within five minutes", got)
	}
	next := r.reconciler(cache)
	if _, err := r.reconcile(next, "inc-b"); !errors.Is(err, ErrOldCRD) {
		t.Fatalf("new process: err = %v, want ErrOldCRD", err)
	}
	r.wantCalls(0)
	if got := probes(); got != 2 {
		t.Errorf("probes = %d, want 2", got)
	}
	if got := r.get("inc-b"); got.ResourceVersion != stored || got.Status.Delivery != nil {
		t.Errorf("the probe changed the incident: resourceVersion %s → %s, delivery %+v", stored, got.ResourceVersion, got.Status.Delivery)
	}

	// The current CRD is applied.
	var installed apiextensionsv1.CustomResourceDefinition
	if err := c.Get(context.Background(), client.ObjectKey{Name: chartCRD(t).Name}, &installed); err != nil {
		t.Fatal(err)
	}
	installed.Spec.Versions = chartCRD(t).Spec.Versions
	if err := c.Update(context.Background(), &installed); err != nil {
		t.Fatal(err)
	}
	// Wait for the API server to store the field: a dry run of the test's own.
	end := time.Now().Add(30 * time.Second)
	for {
		probe := r.get("inc-b")
		probe.Status.Delivery = &v1alpha1.Delivery{Channel: testChannel}
		if err := c.Status().Update(context.Background(), probe, client.DryRunAll); err != nil {
			t.Fatal(err)
		}
		if probe.Status.Delivery != nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the API server does not store status.delivery after the CRD was applied")
		}
		time.Sleep(50 * time.Millisecond)
	}

	if _, err := r.reconcile(next, "inc-b"); !errors.Is(err, ErrOldCRD) {
		t.Fatalf("within five minutes of the last probe: err = %v, want ErrOldCRD", err)
	}
	r.wantCalls(0)
	r.clock.Advance(5 * time.Minute)
	r.deliver(next, "inc-b")
	r.wantCalls(1)
	r.wantDelivered("inc-b")
	if got := probes(); got != 3 {
		t.Errorf("probes = %d, want 3", got)
	}
	r.control(next, "control")
	if got := probes(); got != 3 {
		t.Errorf("probes = %d after a pass, want 3: a pass is remembered", got)
	}
}

func TestDeliverTamperedRecord(t *testing.T) {
	cases := []struct {
		name   string
		tamper func(d *v1alpha1.Delivery, other string)
	}{
		{"another channel", func(d *v1alpha1.Delivery, _ string) { d.Channel = "C9999999999" }},
		{"malformed ts", func(d *v1alpha1.Delivery, _ string) { d.TS = "abc" }},
		{"the ts of another incident", func(d *v1alpha1.Delivery, other string) { d.TS = other }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			rec := r.reconciler(r.c)
			var advice []*v1alpha1.Advice
			for _, name := range []string{"inc-1", "inc-2"} {
				inc, adv := r.unadvised(name)
				advice = append(advice, adv)
				r.create(inc)
				r.deliver(rec, name)
			}
			r.wantCalls(2)
			other := r.get("inc-1").Status.Delivery.TS
			// The assessments arrive, so each message would be edited.
			for i, name := range []string{"inc-1", "inc-2"} {
				r.change(name, func(inc *v1alpha1.Incident) {
					inc.Status.Investigation.Advice = advice[i]
					if name == "inc-2" {
						tc.tamper(inc.Status.Delivery, other)
					}
				})
			}

			tampered := []string{"inc-2"}
			if tc.name == "the ts of another incident" {
				tampered = []string{"inc-1", "inc-2"}
			} else {
				r.deliver(rec, "inc-1") // the untampered one is edited
			}
			before := r.fake.Calls()
			for range 2 {
				for _, name := range tampered {
					r.deliver(rec, name)
				}
			}
			r.wantCalls(before)
			for _, name := range tampered {
				if n := r.refusals(name); n != 1 {
					t.Errorf("%s: %d log lines of refusal, want 1: %q", name, n, r.logs[name])
				}
			}
			r.control(rec, "control")
		})
	}
}

func TestDeliverFailures(t *testing.T) {
	t.Run("unreachable, then delivered", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.fake.FailNext(2, "500")
		r.create(r.advised("inc-b"))

		for i, wait := range []time.Duration{5 * time.Second, 10 * time.Second} {
			res, err := r.reconcile(rec, "inc-b")
			if err != nil || res.RequeueAfter != wait {
				t.Fatalf("attempt %d: %+v, %v; want a requeue after %s", i+1, res, err, wait)
			}
			d := r.get("inc-b").Status.Delivery
			if d == nil || d.State != v1alpha1.DeliveryFailed || d.ErrorClass != ClassUnreachable || d.Attempts != int32(i+1) || d.TS != "" {
				t.Fatalf("attempt %d: delivery = %+v, want Failed/unreachable with %d attempts", i+1, d, i+1)
			}
			r.wantCalls(i + 1)
			// The write of the failure is itself an event: it must not
			// bring the retry forward.
			res, err = r.reconcile(rec, "inc-b")
			if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > wait {
				t.Fatalf("early reconcile: %+v, %v; want a requeue within %s", res, err, wait)
			}
			r.wantCalls(i + 1)
			r.clock.Advance(wait)
		}
		r.deliver(rec, "inc-b")
		r.wantCalls(3)
		r.wantDelivered("inc-b")
		if got := testutil.ToFloat64(rec.Metrics.failures.WithLabelValues(ClassUnreachable)); got != 2 {
			t.Errorf("unreachable failures counted = %v, want 2", got)
		}
	})

	t.Run("edit unreachable, then edited", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		inc, adv := r.unadvised("inc-b")
		r.create(inc)
		r.deliver(rec, "inc-b")
		r.fake.FailNext(1, "500")
		r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
		res, err := r.reconcile(rec, "inc-b")
		if err != nil || res.RequeueAfter != 5*time.Second {
			t.Fatalf("%+v, %v; want a requeue after 5s", res, err)
		}
		if d := r.get("inc-b").Status.Delivery; d.State != v1alpha1.DeliveryFailed || d.ErrorClass != ClassUnreachable || d.Attempts != 1 || d.TS == "" {
			t.Errorf("delivery = %+v, want Failed/unreachable with 1 attempt and the ts", d)
		}
		r.clock.Advance(5 * time.Second)
		r.deliver(rec, "inc-b")
		r.wantCalls(3)
		r.wantDelivered("inc-b")
		if m := r.messageFor("inc-b"); m.Edits != 1 {
			t.Errorf("edits = %d, want 1", m.Edits)
		}
	})

	t.Run("cancelled during the call", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		inc, adv := r.unadvised("inc-e")
		r.create(inc)
		r.deliver(rec, "inc-e")
		r.change("inc-e", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
		r.create(r.advised("inc-p"))

		// Shutdown or lost leadership while Slack has not answered: the
		// call hangs and the reconcile's own context is cancelled.
		r.fake.FailNext(2, "hang")
		for _, name := range []string{"inc-e", "inc-p"} {
			before := r.get(name)
			ctx, cancel := context.WithCancel(context.Background())
			r.mu.Lock()
			r.onCall = cancel
			r.mu.Unlock()
			_, err := r.reconcileCtx(ctx, rec, name)
			r.mu.Lock()
			r.onCall = nil
			r.mu.Unlock()
			cancel()
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s: err = %v, want context.Canceled", name, err)
			}
			after := r.get(name)
			if after.ResourceVersion != before.ResourceVersion || !equality.Semantic.DeepEqual(after.Status.Delivery, before.Status.Delivery) {
				t.Errorf("%s: delivery %+v → %+v, want it unchanged", name, before.Status.Delivery, after.Status.Delivery)
			}
		}
		r.wantCalls(3)
		for _, class := range []string{ClassUnreachable, ClassTimeout} {
			if got := testutil.ToFloat64(rec.Metrics.failures.WithLabelValues(class)); got != 0 {
				t.Errorf("%s failures counted = %v, want 0", class, got)
			}
		}
		// The next attempt is not held back.
		r.deliver(rec, "inc-e")
		r.deliver(rec, "inc-p")
		r.wantDelivered("inc-e")
		r.wantDelivered("inc-p")
	})

	t.Run("stopped after Slack accepted", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		inc, adv := r.unadvised("inc-b")
		r.create(inc)

		// Shutdown or lost leadership just after Slack answered: the
		// reconcile's context is cancelled once the answer is in, and the
		// result must still be stored.
		stopped := func(mutate func()) {
			t.Helper()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.mu.Lock()
			r.onAnswer = cancel
			r.mu.Unlock()
			mutate()
			_, err := r.reconcileCtx(ctx, rec, "inc-b")
			r.mu.Lock()
			r.onAnswer = nil
			r.mu.Unlock()
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if ctx.Err() == nil {
				t.Fatal("test setup: the context was not cancelled")
			}
		}
		stopped(func() {})
		r.wantCalls(1)
		posted := r.wantDelivered("inc-b")

		stopped(func() {
			r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
		})
		r.wantCalls(2)
		if d := r.wantDelivered("inc-b"); d.TS != posted.TS || d.Hash == posted.Hash {
			t.Errorf("delivery after the edit = %+v, want ts %s and a new hash", d, posted.TS)
		}

		// A new process changes nothing.
		r.deliver(r.reconciler(r.c), "inc-b")
		r.wantCalls(2)
	})

	t.Run("rate limited", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.fake.FailNext(1, "429:7")
		r.create(r.advised("inc-b"))
		res, err := r.reconcile(rec, "inc-b")
		if err != nil || res.RequeueAfter != 7*time.Second {
			t.Fatalf("%+v, %v; want a requeue after 7s", res, err)
		}
		if d := r.get("inc-b").Status.Delivery; d.State != v1alpha1.DeliveryFailed || d.ErrorClass != ClassRateLimited || d.Attempts != 1 {
			t.Errorf("delivery = %+v, want Failed/rate_limited with 1 attempt", d)
		}
		r.clock.Advance(7 * time.Second)
		r.deliver(rec, "inc-b")
		r.wantDelivered("inc-b")
	})

	t.Run("a Retry-After over 5m waits 5m", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.create(r.advised("inc-1"))
		r.create(r.advised("inc-2"))
		r.fake.FailNext(1, "429:3600")
		res, err := r.reconcile(rec, "inc-1")
		if err != nil || res.RequeueAfter != 5*time.Minute {
			t.Fatalf("%+v, %v; want a requeue after 5m", res, err)
		}
		limited := r.clock.Now()
		// The pause of the channel is capped as well: the next incident's
		// call waits 5m, not an hour.
		r.deliver(rec, "inc-2")
		r.wantDelivered("inc-2")
		sent := r.sent()
		if len(sent) != 2 || sent[1].at.Sub(limited) != 5*time.Minute {
			t.Fatalf("calls = %+v, want the 429 and a post 5m later", sent)
		}
		r.deliver(rec, "inc-1")
		r.wantDelivered("inc-1")
	})

	t.Run("auth", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.fake.FailNext(1, "invalid_auth")
		r.create(r.advised("inc-b"))
		res, err := r.reconcile(rec, "inc-b")
		if err != nil || res.RequeueAfter != 5*time.Minute {
			t.Fatalf("%+v, %v; want a requeue after 5m", res, err)
		}
		if d := r.get("inc-b").Status.Delivery; d.State != v1alpha1.DeliveryFailed || d.ErrorClass != ClassAuth || d.Attempts != 1 {
			t.Errorf("delivery = %+v, want Failed/auth with 1 attempt", d)
		}
		r.clock.Advance(4 * time.Minute)
		if res, _ := r.reconcile(rec, "inc-b"); res.RequeueAfter != time.Minute {
			t.Errorf("after 4m: requeue after %s, want 1m", res.RequeueAfter)
		}
		r.wantCalls(1)
		r.clock.Advance(time.Minute)
		r.deliver(rec, "inc-b")
		r.wantDelivered("inc-b")
	})

	t.Run("channel", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		r.fake.FailNext(1, "channel_not_found")
		r.create(r.advised("inc-b"))
		res, err := r.reconcile(rec, "inc-b")
		if err != nil || res.RequeueAfter != 5*time.Minute {
			t.Fatalf("%+v, %v; want a requeue after 5m", res, err)
		}
		if d := r.get("inc-b").Status.Delivery; d.State != v1alpha1.DeliveryFailed || d.ErrorClass != ClassChannel || d.Attempts != 1 {
			t.Errorf("delivery = %+v, want Failed/channel with 1 attempt", d)
		}
		r.clock.Advance(5 * time.Minute)
		r.deliver(rec, "inc-b")
		r.wantDelivered("inc-b")
	})

	t.Run("rate limited pauses the channel", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		names := []string{"inc-1", "inc-2", "inc-3"}
		for _, name := range names {
			r.create(r.advised(name))
		}
		r.fake.FailNext(1, "429:7")
		res, err := r.reconcile(rec, "inc-1")
		if err != nil || res.RequeueAfter != 7*time.Second {
			t.Fatalf("%+v, %v; want a requeue after 7s", res, err)
		}
		limited := r.clock.Now()
		for range 2 {
			for _, name := range names {
				if _, err := r.reconcile(rec, name); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, name := range names {
			r.wantDelivered(name)
		}
		sent := r.sent()
		if len(sent) != 4 {
			t.Fatalf("calls = %+v, want the 429 and three posts", sent)
		}
		for _, c := range sent[1:] {
			if c.at.Sub(limited) < 7*time.Second {
				t.Errorf("a call was made %s after the 429, within its Retry-After of 7s", c.at.Sub(limited))
			}
		}
	})

	t.Run("each call has a 10s deadline", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		inc, adv := r.unadvised("inc-b")
		r.create(inc)
		r.deliver(rec, "inc-b")
		r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
		r.deliver(rec, "inc-b")
		r.change("inc-b", resolve)
		r.deliver(rec, "inc-b")
		r.wantCalls(4) // post, edit, closing edit, reply
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.deadlines) != 4 {
			t.Fatalf("requests seen = %d, want 4", len(r.deadlines))
		}
		for i, d := range r.deadlines {
			if !d.ok || d.left > 10*time.Second || d.left < 9*time.Second {
				t.Errorf("request %d: deadline %v, %s left; want 10s", i+1, d.ok, d.left)
			}
		}
	})

	t.Run("a close whose write fails is not repeated", func(t *testing.T) {
		r := newRig(t)
		sp := &statusPatches{}
		rec := r.reconciler(sp.wrap(r.w))
		r.create(r.advised("inc-b"))
		r.deliver(rec, "inc-b")
		r.change("inc-b", resolve)
		sp.mu.Lock()
		sp.failNext = true // constructed: the API server refuses the close's write
		sp.mu.Unlock()
		if _, err := r.reconcile(rec, "inc-b"); err == nil {
			t.Fatal("reconcile succeeded although the status write failed")
		}
		r.wantCalls(3)
		if d := r.get("inc-b").Status.Delivery; d.Closed {
			t.Fatalf("test setup: the close was stored: %+v", d)
		}
		r.deliver(rec, "inc-b")
		r.deliver(rec, "inc-b")
		r.wantCalls(3)
		if d := r.wantDelivered("inc-b"); !d.Closed {
			t.Error("delivery not closed after the retry")
		}
		if m := r.messageFor("inc-b"); m.Edits != 1 || len(m.Replies) != 1 {
			t.Errorf("edits = %d, replies = %q; want 1 and 1", m.Edits, m.Replies)
		}
	})

	t.Run("message deleted", func(t *testing.T) {
		r := newRig(t)
		rec := r.reconciler(r.c)
		inc, adv := r.unadvised("inc-b")
		r.create(inc)
		r.deliver(rec, "inc-b")
		ts := r.get("inc-b").Status.Delivery.TS

		r.fake.FailNext(1, "message_not_found")
		r.change("inc-b", func(inc *v1alpha1.Incident) { inc.Status.Investigation.Advice = adv })
		r.deliver(rec, "inc-b")
		d := r.get("inc-b").Status.Delivery
		if d.State != v1alpha1.DeliveryFailed || d.ErrorClass != ClassRejected || d.TS != ts || !d.Closed {
			t.Errorf("delivery = %+v, want Failed/rejected and closed, keeping ts %s", d, ts)
		}
		r.wantCalls(2)
		r.clock.Advance(10 * time.Minute)
		for range 2 {
			r.deliver(rec, "inc-b")
			r.deliver(r.reconciler(r.c), "inc-b")
		}
		// A new process, and the incident resolves: no closing reply into
		// the thread of the deleted message.
		r.change("inc-b", resolve)
		next := r.reconciler(r.c)
		for range 2 {
			r.deliver(next, "inc-b")
		}
		r.clock.Advance(10 * time.Minute)
		r.deliver(next, "inc-b")
		r.wantCalls(2)
		if n := len(r.fake.Messages()); n != 1 {
			t.Errorf("messages = %d, want 1: the deleted message was posted again", n)
		}
		r.control(rec, "control")
	})
}

// TestDeliverStorm: forty incidents fire at once while Slack answers 429 to
// every third call; each ends Delivered with its own ts, the fake holds forty
// messages, and no two calls were less than a second apart.
func TestDeliverStorm(t *testing.T) {
	r := newRig(t)
	rec := r.reconciler(r.c)
	const n = 40
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("storm-%02d", i)
		r.create(r.advised(names[i]))
	}
	r.fake.FailEvery(3, "429")

	pending := slices.Clone(names)
	for round := 0; len(pending) > 0; round++ {
		if round == 50 {
			t.Fatalf("%d incidents still not delivered after %d rounds", len(pending), round)
		}
		var next []string
		var soonest time.Duration
		for _, name := range pending {
			res, err := r.reconcile(rec, name)
			if err != nil {
				t.Fatalf("reconcile %s: %v", name, err)
			}
			if d := r.get(name).Status.Delivery; d == nil || d.State != v1alpha1.DeliveryDelivered {
				next = append(next, name)
				if res.RequeueAfter <= 0 {
					t.Fatalf("%s is not delivered and not requeued: %+v", name, d)
				}
				if soonest == 0 || res.RequeueAfter < soonest {
					soonest = res.RequeueAfter
				}
			}
		}
		if len(next) == len(pending) {
			r.clock.Advance(soonest)
		}
		pending = next
	}

	msgs := r.fake.Messages()
	if len(msgs) != n {
		t.Fatalf("messages = %d, want %d", len(msgs), n)
	}
	byTS := map[string]int{}
	for _, m := range msgs {
		byTS[m.TS]++
	}
	for _, name := range names {
		d := r.wantDelivered(name)
		if byTS[d.TS] != 1 {
			t.Errorf("%s: ts %s held by %d messages, want 1", name, d.TS, byTS[d.TS])
		}
		byTS[d.TS]++ // a second incident with this ts fails the check above
	}
	sent := r.sent()
	posts := 0
	for i, c := range sent {
		if c.ok && c.method == "chat.postMessage" {
			posts++
		}
		if i > 0 && c.at.Sub(sent[i-1].at) < time.Second {
			t.Errorf("calls %d and %d were %s apart on the test clock", i, i+1, c.at.Sub(sent[i-1].at))
		}
	}
	if posts != n {
		t.Errorf("successful posts = %d, want %d", posts, n)
	}
	if limited := testutil.ToFloat64(rec.Metrics.failures.WithLabelValues(ClassRateLimited)); limited == 0 {
		t.Error("test setup: no call was rate limited")
	}
}

// TestDeliverHostileAlert: an alert name and a model sentence holding
// mentions, a link and emphasis reach the channel as literal text, from the
// Incident through the reconciler to the fake.
func TestDeliverHostileAlert(t *testing.T) {
	r := newRig(t)
	rec := r.reconciler(r.c)
	inc := r.advised("inc-h")
	inc.Spec.AlertName, inc.Spec.Service, inc.Spec.Environment = hostile, hostile, hostile
	inc.Status.Investigation.Advice.Hypotheses[0].Text = hostile
	r.create(inc)
	if got := r.get("inc-h"); got.Spec.AlertName != hostile || got.Status.Investigation.Advice.Hypotheses[0].Text != hostile {
		t.Fatal("test setup: the API server did not store the hostile text")
	}
	b, err := investigate.Brief(r.get("inc-h"), r.know)
	if err != nil || b.Assessment == nil || b.Assessment.Withheld {
		t.Fatalf("test setup: the brief withholds the hostile model sentence (%v)", err)
	}

	r.deliver(rec, "inc-h")
	r.wantDelivered("inc-h")
	m := r.messageFor("inc-h")
	var parsed any
	if err := json.Unmarshal(m.Blocks, &parsed); err != nil {
		t.Fatal(err)
	}
	texts := strings.Join(textObjectsOf(parsed), "\n")
	if strings.Contains(string(m.Blocks), "mrkdwn") || strings.Contains(texts, "<") || strings.Contains(m.Text, "<") {
		t.Errorf("the message holds mrkdwn or <:\n%s\n%s", m.Text, m.Blocks)
	}
	if got := strings.Count(texts, shown); got != 4 { // alert name, service, environment, model sentence
		t.Errorf("the hostile string is shown %d times, want 4:\n%s", got, texts)
	}
}

// textObjectsOf returns the text of every text object within v.
func textObjectsOf(v any) []string {
	var out []string
	switch x := v.(type) {
	case map[string]any:
		if t := x["type"]; t == "plain_text" || t == "mrkdwn" {
			if s, ok := x["text"].(string); ok {
				out = append(out, s)
			}
		}
		for _, e := range x {
			out = append(out, textObjectsOf(e)...)
		}
	case []any:
		for _, e := range x {
			out = append(out, textObjectsOf(e)...)
		}
	}
	return out
}

func TestDeliverUnbuilt(t *testing.T) {
	r := newRig(t)
	rec := r.reconciler(r.c)
	inc := r.advised("inc-u")
	// Constructed: an action the playbook does not have.
	inc.Status.Investigation.Decision = &v1alpha1.DecisionRecord{Kind: "action", ActionID: "test.no-such-action", Hypothesis: "x"}
	r.create(inc)
	stored := r.get("inc-u")
	if _, err := investigate.Brief(stored, r.know); err == nil {
		t.Fatal("test setup: the brief can be built")
	}

	r.deliver(rec, "inc-u")
	r.wantCalls(1)
	d := r.get("inc-u").Status.Delivery
	if d == nil || d.State != v1alpha1.DeliveryDelivered || d.Hash != Unbuilt(stored).Hash() {
		t.Fatalf("delivery = %+v, want Delivered with the hash of the unbuilt message", d)
	}
	if m := r.messageFor("inc-u"); !strings.Contains(string(m.Blocks), "The brief could not be built; run olorin brief inc-u for the reason.") {
		t.Errorf("blocks = %s", m.Blocks)
	}
}
