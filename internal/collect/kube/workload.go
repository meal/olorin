package kube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/internal/evidence"
)

// result is what one read found: a value, or the rows of a table.
type result struct {
	value     float64
	rows      []evidence.Row
	truncated bool
	// missing: there is nothing to measure (no ReplicaSet, no autoscaler, a
	// table without rows). A count of nothing is a value of zero instead.
	missing bool
}

// failure is a read that failed for a reason this package found itself; an
// error of the API server is classed by errorClass. The detail is for the log.
type failure struct{ class, detail string }

func (f *failure) Error() string { return f.detail }

// tooMany turns list's errMorePages into a failure: a count over a part of
// the objects would be wrong without looking wrong. Other errors pass.
func tooMany(what string, err error) error {
	if errors.Is(err, errMorePages) {
		return &failure{evidence.ClassBadResponse, "the namespace holds more " + what + " than the page cap allows"}
	}
	return err
}

// answer makes the read. d is the target's Deployment, already read.
func (s *Source) answer(ctx context.Context, read string, d *appsv1.Deployment, t evidence.Target, w evidence.Window) (result, error) {
	if field, ok := deploymentFields[read]; ok {
		return result{value: float64(field(d))}, nil
	}
	switch read {
	case evidence.ReadRolloutAge, evidence.ReadRolloutRevisionsInWindow:
		created, err := s.revisions(ctx, d, t)
		if err != nil {
			return result{}, err
		}
		return rollout(read, created, w), nil
	case evidence.ReadHPACurrent, evidence.ReadHPADesired, evidence.ReadHPAMax:
		h, err := s.autoscaler(ctx, t)
		switch {
		case err != nil:
			return result{}, err
		case h == nil:
			return result{missing: true}, nil
		}
		return h.result(read), nil
	case evidence.ReadEventsByReason:
		counts := tally{}
		err := s.events(ctx, t, w, func(e *corev1.Event, _ time.Time) { counts.add(e.Reason, weight(e, w.Start)) })
		if err != nil {
			return result{}, tooMany("events", err)
		}
		return counts.table(), nil
	}
	count, isCount := podCounts[read]
	table, isTable := podTables[read]
	if !isCount && !isTable {
		// A read the catalogue knows and this source does not.
		return result{}, &failure{evidence.ClassBadQuery, "read " + strconv.Quote(read) + " is not implemented"}
	}
	pods, err := s.pods(ctx, d, t, w)
	if err != nil {
		return result{}, err
	}
	if isTable {
		return table(pods).table(), nil
	}
	var sum float64
	for _, p := range pods {
		sum += count(p)
	}
	return result{value: sum}, nil
}

// tally sums values under row labels.
type tally map[string]float64

// label makes a row label of text from the cluster (a reason, a pod name);
// ok is false for text that yields none.
func label(raw string) (string, bool) { return evidence.CleanLabel(Printable(raw)) }

// add counts n under the label made of raw. Text that yields no label is
// skipped; texts that yield the same label are counted together.
func (c tally) add(raw string, n float64) {
	if l, ok := label(raw); ok {
		c[l] += n
	}
}

// table is the tally as a result: the evidence.MaxRows largest rows, largest
// first and equal ones in label order, truncated when more existed. Without
// a row the table is missing.
func (c tally) table() result {
	if len(c) == 0 {
		return result{missing: true}
	}
	rows := make([]evidence.Row, 0, len(c))
	for l, v := range c {
		rows = append(rows, evidence.Row{Label: l, Value: v})
	}
	slices.SortFunc(rows, func(a, b evidence.Row) int {
		return cmp.Or(cmp.Compare(b.Value, a.Value), strings.Compare(a.Label, b.Label))
	})
	if len(rows) > evidence.MaxRows {
		return result{rows: rows[:evidence.MaxRows], truncated: true}
	}
	return result{rows: rows}
}

// podState is what the reads use of one pod of the target.
type podState struct {
	name                          string
	ready, pending, unschedulable bool
	restarts                      float64
	// waiting holds the reasons the pod's containers are waiting for, a
	// container between a crash and its restart included (awaitingRestart);
	// terminated the reasons of their last and current terminations that
	// finished inside the window. Init containers count like regular ones;
	// ephemeral containers are not part of the workload.
	waiting, terminated []string
}

// Reasons the kubelet gives. The image reasons are the four of a container
// whose image cannot be had.
const (
	reasonCrashLoop = "CrashLoopBackOff"
	reasonOOMKilled = "OOMKilled"
)

var imageReasons = []string{"ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull"}

// one is 1 when the pod counts and 0 when it does not.
func one(counts bool) float64 {
	if counts {
		return 1
	}
	return 0
}

// podCounts maps a scalar pod read to what one pod adds to it.
var podCounts = map[string]func(podState) float64{
	evidence.ReadPodsTotal:         func(podState) float64 { return 1 },
	evidence.ReadPodsReady:         func(p podState) float64 { return one(p.ready) },
	evidence.ReadPodsNotReady:      func(p podState) float64 { return one(!p.ready) },
	evidence.ReadPodsPending:       func(p podState) float64 { return one(p.pending) },
	evidence.ReadPodsUnschedulable: func(p podState) float64 { return one(p.unschedulable) },
	evidence.ReadPodsRestarts:      func(p podState) float64 { return p.restarts },
	evidence.ReadPodsCrashLooping:  func(p podState) float64 { return one(slices.Contains(p.waiting, reasonCrashLoop)) },
	evidence.ReadPodsImagePullFailing: func(p podState) float64 {
		return one(slices.ContainsFunc(p.waiting, func(r string) bool { return slices.Contains(imageReasons, r) }))
	},
	evidence.ReadPodsOOMKilled: func(p podState) float64 { return one(slices.Contains(p.terminated, reasonOOMKilled)) },
}

// podTables maps a table pod read to its rows.
var podTables = map[string]func([]podState) tally{
	evidence.ReadPodsWaitingByReason:    func(pods []podState) tally { return podsBy(pods, func(p podState) []string { return p.waiting }) },
	evidence.ReadPodsTerminatedByReason: func(pods []podState) tally { return podsBy(pods, func(p podState) []string { return p.terminated }) },
	evidence.ReadPodsRestartsByPod: func(pods []podState) tally {
		counts := tally{}
		for _, p := range pods {
			if p.restarts > 0 {
				counts.add(p.name, p.restarts)
			}
		}
		return counts
	},
}

// podsBy counts pods under each label its reasons yield: a pod counts once
// per label, however many of its containers share the reason.
func podsBy(pods []podState, reasons func(podState) []string) tally {
	counts := tally{}
	for _, p := range pods {
		var seen []string
		for _, raw := range reasons(p) {
			if l, ok := label(raw); ok && !slices.Contains(seen, l) {
				seen = append(seen, l)
				counts[l]++
			}
		}
	}
	return counts
}

// selector is the Deployment's pod selector. An API server holds no
// Deployment without one; should one be read, an absent or empty selector
// is refused, because the list it would send selects every pod of the
// namespace.
func selector(d *appsv1.Deployment) (labels.Selector, error) {
	if d.Spec.Selector == nil {
		return nil, &failure{evidence.ClassBadResponse, "the Deployment has no selector"}
	}
	sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		return nil, &failure{evidence.ClassBadResponse, "the Deployment's selector: " + err.Error()}
	}
	if sel.Empty() {
		return nil, &failure{evidence.ClassBadResponse, "the Deployment's selector is empty"}
	}
	return sel, nil
}

// pods lists the pods of the target: the pods of its namespace that the
// Deployment's selector matches and whose phase is neither Succeeded nor
// Failed.
func (s *Source) pods(ctx context.Context, d *appsv1.Deployment, t evidence.Target, w evidence.Window) ([]podState, error) {
	sel, err := selector(d)
	if err != nil {
		return nil, err
	}
	var out []podState
	err = list(ctx, s, func(l *corev1.PodList) {
		for i := range l.Items {
			p := &l.Items[i]
			// The server has applied the selector; a pod it should not
			// have returned is still not the target's.
			if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed || !sel.Matches(labels.Set(p.Labels)) {
				continue
			}
			out = append(out, summary(p, w))
		}
	}, client.InNamespace(t.Namespace), client.MatchingLabelsSelector{Selector: sel})
	if err != nil {
		return nil, tooMany("pods of the Deployment", err)
	}
	return out, nil
}

// summary reduces a pod to what the reads use.
func summary(p *corev1.Pod, w evidence.Window) podState {
	out := podState{name: p.Name, pending: p.Status.Phase == corev1.PodPending}
	for _, c := range p.Status.Conditions {
		switch c.Type {
		case corev1.PodReady:
			out.ready = c.Status == corev1.ConditionTrue
		case corev1.PodScheduled:
			out.unschedulable = c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable
		}
	}
	for n, statuses := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for i := range statuses {
			c := &statuses[i]
			out.restarts += float64(c.RestartCount)
			switch {
			case c.State.Waiting != nil:
				out.waiting = append(out.waiting, c.State.Waiting.Reason)
			case awaitingRestart(p, c, n == 0):
				out.waiting = append(out.waiting, reasonCrashLoop)
			}
			for _, end := range []*corev1.ContainerStateTerminated{c.State.Terminated, c.LastTerminationState.Terminated} {
				if end != nil && inWindow(end.FinishedAt.Time, w) {
					out.terminated = append(out.terminated, end.Reason)
				}
			}
		}
	}
	return out
}

// awaitingRestart reports whether c is between a crash and its restart: it
// is terminated now, the kubelet has restarted it before and will start it
// again. Such a container is in the kubelet's restart back-off, and
// "waiting, CrashLoopBackOff" is what the kubelet calls that. But the kubelet
// writes that status late: seen with 1.37, the container stays "terminated"
// for the whole back-off and turns "waiting" only as it ends, or when the
// periodic resync comes by, about a minute in. A read made in between would
// find a crash loop only by luck, so the container is counted as waiting for
// the back-off from the moment it is in it.
//
// The first exit of a container is not counted: the kubelet restarts it at
// once. Neither is a container that will not be started again: one of a pod
// that is being deleted, one the restart policy leaves as it is, and an init
// container that has done its work.
func awaitingRestart(p *corev1.Pod, c *corev1.ContainerStatus, init bool) bool {
	end := c.State.Terminated
	if end == nil || c.RestartCount == 0 || p.DeletionTimestamp != nil {
		return false
	}
	switch p.Spec.RestartPolicy {
	case corev1.RestartPolicyAlways:
		return !init || end.ExitCode != 0
	case corev1.RestartPolicyOnFailure:
		return end.ExitCode != 0
	}
	return false
}

// revisions returns when each ReplicaSet of the target was created. A
// ReplicaSet is the target's when the Deployment is its controller owner;
// the list is narrowed to the Deployment's selector, which every ReplicaSet
// it controls matches, so that a namespace full of other workloads'
// ReplicaSets does not reach the page cap.
func (s *Source) revisions(ctx context.Context, d *appsv1.Deployment, t evidence.Target) ([]time.Time, error) {
	sel, err := selector(d)
	if err != nil {
		return nil, err
	}
	var created []time.Time
	err = list(ctx, s, func(l *appsv1.ReplicaSetList) {
		for i := range l.Items {
			if rs := &l.Items[i]; controls(d, rs) {
				created = append(created, rs.CreationTimestamp.Time)
			}
		}
	}, client.InNamespace(t.Namespace), client.MatchingLabelsSelector{Selector: sel})
	if err != nil {
		return nil, tooMany("ReplicaSets of the Deployment", err)
	}
	return created, nil
}

// controls reports whether d is the controller owner of o. The UID tells a
// Deployment from an earlier one of the same name.
func controls(d *appsv1.Deployment, o metav1.Object) bool {
	ref := metav1.GetControllerOfNoCopy(o)
	return ref != nil && ref.Kind == "Deployment" && ref.Name == d.Name && ref.UID == d.UID
}

// rollout answers the two rollout reads from the creation times of the
// target's ReplicaSets.
func rollout(read string, created []time.Time, w evidence.Window) result {
	if read == evidence.ReadRolloutRevisionsInWindow {
		n := 0
		for _, at := range created {
			if inWindow(at, w) {
				n++
			}
		}
		return result{value: float64(n)}
	}
	// A ReplicaSet created after the window closed (the read comes later)
	// is not the window's: it has no age there, and a zero for it would
	// look measured. The age is that of the newest one the window saw.
	var newest time.Time
	for _, at := range created {
		if !at.After(w.End) && at.After(newest) {
			newest = at
		}
	}
	if newest.IsZero() {
		return result{missing: true}
	}
	return result{value: w.End.Sub(newest).Seconds()}
}

// hpa is what the reads use of the target's autoscaler.
type hpa struct {
	current, desired, max int32
	// observed: the autoscaler's controller has written its status. Until
	// then current and desired are the zero of an empty status, not counts.
	observed bool
}

// result answers one of the three autoscaler reads.
func (h *hpa) result(read string) result {
	switch {
	case read == evidence.ReadHPAMax:
		return result{value: float64(h.max)}
	case !h.observed:
		return result{missing: true}
	case read == evidence.ReadHPACurrent:
		return result{value: float64(h.current)}
	}
	return result{value: float64(h.desired)}
}

// autoscaler returns the one HorizontalPodAutoscaler whose scaleTargetRef
// names the target Deployment, nil when there is none, and a failure of
// class multiple_series when there are several: which one decides is then
// not for this read to guess.
func (s *Source) autoscaler(ctx context.Context, t evidence.Target) (*hpa, error) {
	var found []hpa
	err := list(ctx, s, func(l *autoscalingv2.HorizontalPodAutoscalerList) {
		for i := range l.Items {
			h := &l.Items[i]
			if !scales(h.Spec.ScaleTargetRef, t.Deployment) {
				continue
			}
			st := h.Status
			found = append(found, hpa{
				current: st.CurrentReplicas, desired: st.DesiredReplicas, max: h.Spec.MaxReplicas,
				observed: st.ObservedGeneration != nil || len(st.Conditions) > 0 || st.CurrentReplicas != 0 || st.DesiredReplicas != 0,
			})
		}
	}, client.InNamespace(t.Namespace))
	switch {
	case err != nil:
		return nil, tooMany("autoscalers", err)
	case len(found) == 0:
		return nil, nil
	case len(found) > 1:
		return nil, &failure{evidence.ClassMultipleSeries, fmt.Sprintf("%d autoscalers scale the Deployment", len(found))}
	}
	return &found[0], nil
}

// scales reports whether ref names the Deployment: kind Deployment, its
// name, and the apps group when the reference gives a version at all.
func scales(ref autoscalingv2.CrossVersionObjectReference, deployment string) bool {
	if ref.Kind != "Deployment" || ref.Name != deployment {
		return false
	}
	if ref.APIVersion == "" {
		return true
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == appsv1.GroupName
}

// weight is how often an event occurred in the window that began at start.
// An event's count (its series count, else its count, else one) is of all
// its occurrences since the first. That is the number for the window when
// the first lies in it. An event first seen before start has occurred in the
// window at least once, the occurrence that dates it there, and how many of
// the others did it does not say: it weighs one.
func weight(e *corev1.Event, start time.Time) float64 {
	switch {
	case firstSeen(e).Before(start):
		return 1
	case e.Series != nil && e.Series.Count > 0:
		return float64(e.Series.Count)
	case e.Count > 0:
		return float64(e.Count)
	}
	return 1
}

// firstSeen is the earliest of eventTime, firstTimestamp, lastTimestamp and
// series.lastObservedTime that is set: an event written through core/v1
// dates its first occurrence with firstTimestamp, one written through
// events.k8s.io with eventTime. Zero if none is set.
func firstSeen(e *corev1.Event) time.Time {
	times := []time.Time{e.EventTime.Time, e.FirstTimestamp.Time, e.LastTimestamp.Time}
	if e.Series != nil {
		times = append(times, e.Series.LastObservedTime.Time)
	}
	var first time.Time
	for _, t := range times {
		if !t.IsZero() && (first.IsZero() || t.Before(first)) {
			first = t
		}
	}
	return first
}
