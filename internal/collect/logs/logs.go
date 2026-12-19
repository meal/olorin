// Package logs reads the tail of container logs of a target workload and
// reduces it to a few line patterns. Log text is untrusted: it is cleaned,
// cut and stripped of token-like strings before it is kept.
package logs

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/internal/evidence"
)

// Limits.
const (
	MaxExcerpts = 2          // containers read per investigation
	MaxPatterns = 5          // patterns kept per excerpt
	MaxSample   = 200        // bytes of a pattern's sample
	MaxBytes    = 256 * 1024 // bytes kept of a container's log tail
)

const (
	// defaultTailLines is how many lines are asked for when Source.TailLines
	// is not set.
	defaultTailLines = 200
	// readTimeout bounds finding the containers, and then each container's
	// read (every attempt: the previous log and then the current one, and a
	// tail too large asked for again with fewer lines).
	readTimeout = 5 * time.Second
	// listLimit is the page size of the pod list; maxPages bounds how many
	// pages are followed (2,000 pods).
	listLimit = 200
	maxPages  = 10
)

// Tailer opens the last lines of one container's log. previous selects the
// container's previous, terminated instance. The caller closes the stream.
type Tailer interface {
	Tail(ctx context.Context, namespace, pod, container string, previous bool, lines, limitBytes int64) (io.ReadCloser, error)
}

// Pattern is a group of lines that differ only in numbers and identifiers.
type Pattern struct {
	Count  int
	Sample string // the newest line of the group, cleaned, cut and redacted
}

// Excerpt is the reduced tail of one container's log.
type Excerpt struct {
	ID         string // L1, L2
	Pod        string
	Container  string
	Previous   bool
	State      evidence.State
	ErrorClass string // when State is StateError: unreachable, timeout, forbidden or bad_response
	Detail     string // error text, for the log only
	Lines      int
	Truncated  bool // the tail was larger than MaxBytes: Lines are its newest
	Patterns   []Pattern
}

// Source reads log excerpts of a target's pods.
type Source struct {
	// Pods gets the target's Deployment and lists its pods (uncached).
	Pods client.Reader
	Logs Tailer
	// TailLines is how many lines are asked for per container; 0 → 200.
	TailLines int

	// timeout, pageLimit and pages override readTimeout, listLimit and
	// maxPages in tests.
	timeout   time.Duration
	pageLimit int64
	pages     int
}

// Excerpts picks at most MaxExcerpts containers of the target's pods, the
// most restarted first (ties: pod name, container name), and reads each
// one's log tail: that of the last instance that ended when the container
// has restarted, else the current one's. The last instance that ended is the
// previous one while the container runs or waits for its next start, and the
// current one while the container is terminated (between a crash and its
// restart, which is most of a crash loop's back-off): the kubelet has then
// discarded the instance before it. If the API server has no previous log,
// or the kubelet says in its place that it has none (gonePrefix), the
// current one is read instead. A container without a log, with only blank
// lines in it, or with the kubelet's line in place of the log last asked
// for, is an Excerpt in StateMissing.
//
// A tail of more than MaxBytes is cut to its newest lines and marked
// Truncated: see tail.
//
// It never fails: an unreadable log is an Excerpt in StateError. When the
// containers themselves cannot be found (the Deployment or the pod list
// cannot be read, or more pods match than are paged through), the result is
// one Excerpt in StateError that names no pod and no container, so that "not
// read" is never taken for "nothing to read". Without a Deployment, or
// without a pod of it that reports a container, it returns nil.
func (s *Source) Excerpts(ctx context.Context, t evidence.Target) []Excerpt {
	picked, class, detail := s.pick(ctx, t)
	if class != "" {
		return []Excerpt{{ID: "L1", State: evidence.StateError, ErrorClass: class, Detail: detail}}
	}
	var out []Excerpt
	for i, c := range picked {
		e := s.read(ctx, t.Namespace, c)
		e.ID = "L" + strconv.Itoa(i+1)
		out = append(out, e)
	}
	return out
}

// container is one container of a pod of the target.
type container struct {
	pod, name string
	restarts  int32
	// ended is set while the container's current instance is terminated.
	ended bool
}

// gonePrefix starts the one line a kubelet (seen with 1.37) answers with,
// status 200, when it is asked for the log of an instance it has discarded:
// "unable to retrieve container logs for containerd://<id>". It is the
// kubelet's text, not the workload's.
const gonePrefix = "unable to retrieve container logs for "

// pick returns the containers to read, in order. A pod of the target is a
// pod in the target namespace that the Deployment's selector matches and
// whose phase is neither Succeeded nor Failed; its init and regular
// containers that have a status count. On failure class is set and detail
// holds the error text, for the log only.
func (s *Source) pick(ctx context.Context, t evidence.Target) (picked []container, class, detail string) {
	ctx, cancel := context.WithTimeout(ctx, s.readTimeout())
	defer cancel()

	var d appsv1.Deployment
	err := s.Pods.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Deployment}, &d)
	switch {
	case apierrors.IsNotFound(err):
		return nil, "", ""
	case err != nil:
		return nil, errorClass(ctx, err), err.Error()
	}
	if d.Spec.Selector == nil || len(d.Spec.Selector.MatchLabels)+len(d.Spec.Selector.MatchExpressions) == 0 {
		// An empty selector would match every pod of the namespace; the API
		// server does not admit one for a Deployment.
		return nil, "", ""
	}
	selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		return nil, evidence.ClassBadResponse, err.Error()
	}

	limit, pages := s.pageLimit, s.pages
	if limit <= 0 {
		limit = listLimit
	}
	if pages <= 0 {
		pages = maxPages
	}
	var all []container
	var token string
	for page := 1; ; page++ {
		var list corev1.PodList
		opts := []client.ListOption{
			client.InNamespace(t.Namespace), client.MatchingLabelsSelector{Selector: selector},
			client.Limit(limit), client.Continue(token),
		}
		if err := s.Pods.List(ctx, &list, opts...); err != nil {
			return nil, errorClass(ctx, err), err.Error()
		}
		for i := range list.Items {
			p := &list.Items[i]
			if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			for _, statuses := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
				for _, cs := range statuses {
					all = append(all, container{pod: p.Name, name: cs.Name, restarts: cs.RestartCount, ended: cs.State.Terminated != nil})
				}
			}
		}
		token = list.Continue
		if token == "" {
			break
		}
		if page == pages {
			// The most restarted container may be on a page not read.
			return nil, evidence.ClassBadResponse, "pod list truncated: more pods than the page cap allows"
		}
	}
	slices.SortFunc(all, func(a, b container) int {
		return cmp.Or(cmp.Compare(b.restarts, a.restarts), cmp.Compare(a.pod, b.pod), cmp.Compare(a.name, b.name))
	})
	return all[:min(len(all), MaxExcerpts)], "", ""
}

// read reads and reduces the log tail of one container.
func (s *Source) read(ctx context.Context, namespace string, c container) Excerpt {
	lines := int64(s.TailLines)
	if lines <= 0 {
		lines = defaultTailLines
	}
	ctx, cancel := context.WithTimeout(ctx, s.readTimeout())
	defer cancel()

	previous := c.restarts > 0 && !c.ended
	e, refused := s.tail(ctx, namespace, c, previous, lines)
	if previous && (refused || kubeletLine(e)) {
		// The kubelet no longer has the previous instance's log.
		e, _ = s.tail(ctx, namespace, c, false, lines)
	}
	if kubeletLine(e) {
		// Whichever instance was asked for, the kubelet's own line is not a
		// log of the workload.
		e = Excerpt{Pod: c.pod, Container: c.name, Previous: e.Previous, State: evidence.StateMissing}
	}
	return e
}

// kubeletLine reports whether e holds, in place of a log, the one line a
// kubelet answers with for an instance it has discarded (gonePrefix).
func kubeletLine(e Excerpt) bool {
	return e.State == evidence.StateAvailable && e.Lines == 1 && strings.HasPrefix(e.Patterns[0].Sample, gonePrefix)
}

// tail reads and reduces the last lines of one instance of a container. The
// kubelet sends the tail from its oldest line on and stops at the byte
// limit, so a tail larger than MaxBytes arrives without its newest lines,
// the ones that say why the container ended. Such a tail is asked for again
// with half as many lines, until it fits or is one line; the Excerpt is then
// Truncated and holds the newest lines. A read that fails on the way is the
// Excerpt's error; one that finds no line keeps what the read before it
// showed.
//
// refused is set, and e is not for use, when the API server refuses the
// previous instance's log as a bad request: it has none.
func (s *Source) tail(ctx context.Context, namespace string, c container, previous bool, lines int64) (e Excerpt, refused bool) {
	var larger Excerpt // what the read before, of more lines, showed
	for halved := false; ; halved, lines = true, lines/2 {
		// One byte more than is kept is asked for: it tells a log that ends
		// at the limit from one that was cut there.
		stream, err := s.Logs.Tail(ctx, namespace, c.pod, c.name, previous, lines, MaxBytes+1)
		if previous && apierrors.IsBadRequest(err) {
			return Excerpt{}, true
		}
		e = reduced(ctx, Excerpt{Pod: c.pod, Container: c.name, Previous: previous}, stream, err)
		switch {
		case halved && e.State == evidence.StateMissing:
			// The fewer lines are all blank (or the log has gone since): the
			// container has a log, and what was read of it is kept.
			return larger, false
		case e.Truncated && lines > 1:
			larger = e
			continue
		}
		e.Truncated = e.Truncated || (halved && e.State == evidence.StateAvailable)
		return e, false
	}
}

// reduced turns the answer to one Tail call into e's state and patterns, and
// closes the stream.
func reduced(ctx context.Context, e Excerpt, stream io.ReadCloser, err error) Excerpt {
	fail := func(class, detail string) Excerpt {
		e.State, e.ErrorClass, e.Detail = evidence.StateError, class, detail
		return e
	}
	switch {
	case apierrors.IsBadRequest(err), apierrors.IsNotFound(err):
		// The container has not started yet, or the pod is gone.
		e.State = evidence.StateMissing
		return e
	case err != nil:
		return fail(errorClass(ctx, err), err.Error())
	case stream == nil:
		return fail(evidence.ClassBadResponse, "no log stream")
	}
	defer func() { _ = stream.Close() }()

	tail := &limited{r: stream, left: MaxBytes}
	n, patterns := reduce(tail, func() bool { return tail.over })
	switch {
	case tail.err != nil:
		// A log that broke off is not shown as if it were the whole tail.
		return fail(errorClass(ctx, tail.err), tail.err.Error())
	case n == 0:
		e.State = evidence.StateMissing
		return e
	}
	e.State, e.Lines, e.Truncated, e.Patterns = evidence.StateAvailable, n, tail.over, patterns
	return e
}

func (s *Source) readTimeout() time.Duration {
	if s.timeout > 0 {
		return s.timeout
	}
	return readTimeout
}

// limited reads at most left bytes of r and then ends. over tells whether r
// held more; err is the error that ended r, unless it simply ended.
type limited struct {
	r    io.Reader
	left int
	over bool
	err  error
}

func (l *limited) Read(p []byte) (int, error) {
	if l.err != nil {
		return 0, l.err
	}
	if l.left == 0 {
		var one [1]byte
		for {
			n, err := l.r.Read(one[:])
			if n > 0 {
				l.over = true
				return 0, io.EOF
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					l.err = err
				}
				return 0, err
			}
		}
	}
	n, err := l.r.Read(p[:min(len(p), l.left)])
	l.left -= n
	if err != nil && !errors.Is(err, io.EOF) {
		l.err = err
	}
	return n, err
}

// errorClass maps a failed read to an error class; the error text goes only
// to Excerpt.Detail, for the log.
func errorClass(ctx context.Context, err error) string {
	var ne net.Error
	switch {
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return evidence.ClassForbidden
	case ctx.Err() != nil, errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), (errors.As(err, &ne) && ne.Timeout()):
		return evidence.ClassTimeout
	}
	// An answer of the API server that says neither is not understood,
	// unless it says that the server, or the kubelet behind it, failed.
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Code < http.StatusInternalServerError {
		return evidence.ClassBadResponse
	}
	return evidence.ClassUnreachable
}

// ClientTailer reads container logs through the API server (get on
// pods/log).
type ClientTailer struct {
	Client kubernetes.Interface
}

var _ Tailer = ClientTailer{}

// Tail opens the log of one container. lines and limitBytes bound what the
// kubelet sends; a value that is not positive leaves that bound out. A
// refusal is an error of k8s.io/apimachinery/pkg/api/errors: BadRequest when
// the container has no such log (yet).
func (t ClientTailer) Tail(ctx context.Context, namespace, pod, container string, previous bool, lines, limitBytes int64) (io.ReadCloser, error) {
	opts := &corev1.PodLogOptions{Container: container, Previous: previous}
	if lines > 0 {
		opts.TailLines = &lines
	}
	if limitBytes > 0 {
		opts.LimitBytes = &limitBytes
	}
	return t.Client.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
}
