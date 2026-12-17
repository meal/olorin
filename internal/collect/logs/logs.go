// Package logs reads the tail of container logs of a target workload and
// reduces it to a few line patterns. Log text is untrusted: it is cleaned,
// cut and stripped of token-like strings before it is kept.
package logs

import (
	"context"
	"io"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/internal/evidence"
)

// Limits.
const (
	MaxExcerpts = 2          // containers read per investigation
	MaxPatterns = 5          // patterns kept per excerpt
	MaxSample   = 200        // bytes of a pattern's sample
	MaxBytes    = 256 * 1024 // bytes read per container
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
	Truncated  bool
	Patterns   []Pattern
}

// Source reads log excerpts of a target's pods.
type Source struct {
	// Pods lists the target's pods (uncached).
	Pods client.Reader
	Logs Tailer
	// TailLines is how many lines are asked for per container; 0 → 200.
	TailLines int
}

// Excerpts picks at most MaxExcerpts containers of the target's pods, the
// most restarted first, and reads each one's log tail: the previous
// instance's when the container has restarted, else the current one's. It
// never fails: an unreadable log is an Excerpt in StateError. Without a pod
// it returns nil.
func (s *Source) Excerpts(_ context.Context, _ evidence.Target) []Excerpt { return nil }

// Reduce reads lines from r and groups them: see the package comment.
func Reduce(_ io.Reader) (lines int, patterns []Pattern) { return 0, nil }
