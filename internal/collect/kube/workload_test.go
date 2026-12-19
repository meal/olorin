package kube

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meal/olorin/internal/evidence"
)

// The tests in this file run against controller-runtime's fake client and
// need no API server. The fake keeps objects as they are given, status
// included, and filters lists by namespace and label selector. It ignores
// Limit and Continue; pager adds those.

const shop = "shop"

func fakeClient(objs ...client.Object) client.WithWatch {
	return fake.NewClientBuilder().WithObjects(objs...).Build()
}

// workload is a Deployment as the API server returns one: with a UID and a
// selector.
func workload(name string) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: shop, Name: name, UID: types.UID("uid-" + name)},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](5), Selector: &metav1.LabelSelector{MatchLabels: labels}},
		Status:     appsv1.DeploymentStatus{Replicas: 5, ReadyReplicas: 2, UpdatedReplicas: 4, UnavailableReplicas: 3},
	}
}

type podOpt func(*corev1.Pod)

// pod is a running, ready pod of demo-worker, changed by opts.
func pod(name string, opts ...podOpt) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: shop, Name: name, Labels: map[string]string{"app": "demo-worker"}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func inPhase(ph corev1.PodPhase) podOpt { return func(p *corev1.Pod) { p.Status.Phase = ph } }
func labelled(app string) podOpt {
	return func(p *corev1.Pod) { p.Labels = map[string]string{"app": app} }
}
func inNamespace(ns string) podOpt { return func(p *corev1.Pod) { p.Namespace = ns } }

func notReady(p *corev1.Pod) {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == corev1.PodReady {
			p.Status.Conditions[i].Status = corev1.ConditionFalse
		}
	}
}

// unschedulable is what the scheduler writes on a pod it finds no node for.
func unschedulable(p *corev1.Pod) {
	p.Status.Phase = corev1.PodPending
	p.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable},
	}
}

func regular(cs ...corev1.ContainerStatus) podOpt {
	return func(p *corev1.Pod) { p.Status.ContainerStatuses = cs }
}

func initial(cs ...corev1.ContainerStatus) podOpt {
	return func(p *corev1.Pod) { p.Status.InitContainerStatuses = cs }
}

func running(restarts int32) corev1.ContainerStatus {
	return corev1.ContainerStatus{RestartCount: restarts, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
}

func waiting(reason string, restarts int32) corev1.ContainerStatus {
	return corev1.ContainerStatus{RestartCount: restarts, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}
}

func terminated(reason string, finished time.Time) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reason, FinishedAt: metav1.NewTime(finished)}}
}

// stopped is a container that is terminated now.
func stopped(reason string, finished time.Time, restarts int32) corev1.ContainerStatus {
	return corev1.ContainerStatus{RestartCount: restarts, State: terminated(reason, finished)}
}

// after gives cs a previous instance that terminated with reason.
func after(reason string, finished time.Time, cs corev1.ContainerStatus) corev1.ContainerStatus {
	cs.LastTerminationState = terminated(reason, finished)
	return cs
}

func ago(d time.Duration) time.Time { return t0.Add(-d) }

// crowd is the target Deployment, pods in every state the reads tell apart,
// and pods that are not the target's and must never be counted.
func crowd() []client.Object {
	okay := pod("ok", regular(running(0)))
	// A debug container is not part of the workload.
	okay.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{waiting("ErrImagePull", 100)}
	return []client.Object{
		workload("demo-worker"),
		okay,
		// Crash-looping; its init container restarted too and finished
		// before the window.
		pod("crash", notReady,
			initial(stopped("Completed", ago(20*time.Minute), 2)),
			regular(after("Error", ago(2*time.Minute), waiting("CrashLoopBackOff", 7)))),
		// Two containers that cannot pull: one pod, two reasons.
		pod("pull", inPhase(corev1.PodPending), notReady, regular(waiting("ImagePullBackOff", 0), waiting("ErrImagePull", 0))),
		pod("oom", regular(after("OOMKilled", ago(5*time.Minute), running(1)))),
		pod("oom-old", regular(after("OOMKilled", ago(2*time.Hour), running(3)))),
		pod("stuck", unschedulable),
		pod("init", inPhase(corev1.PodPending), notReady, initial(waiting("CrashLoopBackOff", 4))),

		pod("done", inPhase(corev1.PodSucceeded), notReady, regular(after("OOMKilled", ago(time.Minute), waiting("CrashLoopBackOff", 9)))),
		pod("failed", unschedulable, inPhase(corev1.PodFailed), regular(stopped("OOMKilled", ago(time.Minute), 5))),
		pod("other", labelled("other"), notReady, regular(after("OOMKilled", ago(time.Minute), waiting("CrashLoopBackOff", 11)))),
		pod("elsewhere", inNamespace("bank"), notReady, regular(after("OOMKilled", ago(time.Minute), waiting("CrashLoopBackOff", 13)))),
	}
}

func query(read string) evidence.Query {
	q := evidence.Query{ID: "worker.x", Unit: "pods", Aggregate: "last", Source: evidence.SourceKubernetes, Read: read}
	if evidence.IsTableRead(read) {
		q.Shape = evidence.ShapeTable
	}
	return q
}

// collectWith reads through s and checks what every answer carries, whatever
// its state.
func collectWith(t *testing.T, s *Source, read string) evidence.Evidence {
	t.Helper()
	ev := s.Collect(t.Context(), query(read), target(shop), win)
	frame := evidence.Evidence{
		Source: evidence.SourceKubernetes, QueryID: "worker.x", Unit: "pods", Start: win.Start, End: win.End,
		Link: "kubernetes:deployments/shop/demo-worker",
	}
	got := ev
	got.State, got.Value, got.Rows, got.Truncated, got.ObservedAt, got.ErrorClass, got.Detail = "", 0, nil, false, time.Time{}, "", ""
	if !reflect.DeepEqual(got, frame) {
		t.Errorf("%s: got %+v\nwant the frame %+v", read, got, frame)
	}
	return ev
}

func collect(t *testing.T, r client.Reader, read string) evidence.Evidence {
	t.Helper()
	return collectWith(t, source(r), read)
}

func wantValue(t *testing.T, read string, ev evidence.Evidence, want float64) {
	t.Helper()
	if ev.State != evidence.StateAvailable || ev.Value != want || ev.Rows != nil || ev.Truncated ||
		!ev.ObservedAt.Equal(t0) || ev.ErrorClass != "" || ev.Detail != "" {
		t.Errorf("%s: got %+v, want available %v observed at the time of the read", read, ev, want)
	}
}

func wantRows(t *testing.T, read string, ev evidence.Evidence, truncated bool, want ...evidence.Row) {
	t.Helper()
	if ev.State != evidence.StateAvailable || !slices.Equal(ev.Rows, want) || ev.Truncated != truncated || ev.Value != 0 ||
		!ev.ObservedAt.Equal(t0) || ev.ErrorClass != "" || ev.Detail != "" {
		t.Errorf("%s: got %+v\nwant available rows %v, truncated %v, observed at the time of the read", read, ev, want, truncated)
	}
}

func wantMissing(t *testing.T, read string, ev evidence.Evidence) {
	t.Helper()
	if ev.State != evidence.StateMissing || ev.Value != 0 || ev.Rows != nil || ev.Truncated ||
		!ev.ObservedAt.IsZero() || ev.ErrorClass != "" || ev.Detail != "" {
		t.Errorf("%s: got %+v, want missing and nothing else", read, ev)
	}
}

func wantError(t *testing.T, read string, ev evidence.Evidence, class string) {
	t.Helper()
	if ev.State != evidence.StateError || ev.ErrorClass != class || ev.Detail == "" || ev.Value != 0 || ev.Rows != nil ||
		ev.Truncated || !ev.ObservedAt.IsZero() {
		t.Errorf("%s: got %+v, want error %s with a detail and no value", read, ev, class)
	}
}

func row(label string, value float64) evidence.Row { return evidence.Row{Label: label, Value: value} }

func TestPodCounts(t *testing.T) {
	c := fakeClient(crowd()...)
	for read, want := range map[string]float64{
		evidence.ReadPodsTotal:            7,
		evidence.ReadPodsReady:            3,
		evidence.ReadPodsNotReady:         4,
		evidence.ReadPodsPending:          3,
		evidence.ReadPodsUnschedulable:    1,
		evidence.ReadPodsRestarts:         17, // crash 7 and its init container 2, oom 1, oom-old 3, init 4
		evidence.ReadPodsCrashLooping:     2,
		evidence.ReadPodsImagePullFailing: 1,
		evidence.ReadPodsOOMKilled:        1,
	} {
		t.Run(read, func(t *testing.T) { wantValue(t, read, collect(t, c, read), want) })
	}
}

func TestPodTables(t *testing.T) {
	c := fakeClient(crowd()...)
	wantRows(t, "waiting", collect(t, c, evidence.ReadPodsWaitingByReason), false,
		row("CrashLoopBackOff", 2), row("ErrImagePull", 1), row("ImagePullBackOff", 1))
	wantRows(t, "terminated", collect(t, c, evidence.ReadPodsTerminatedByReason), false,
		row("Error", 1), row("OOMKilled", 1))
	wantRows(t, "restarts", collect(t, c, evidence.ReadPodsRestartsByPod), false,
		row("crash", 9), row("init", 4), row("oom-old", 3), row("oom", 1))
}

// everything is a target with something to say for every read.
func everything() []client.Object {
	d := workload("demo-worker")
	e := event(shop, "scaled", "Deployment", "demo-worker")
	e.LastTimestamp = metav1.NewTime(ago(time.Minute))
	return append(crowd(),
		replicaSet("demo-worker-1", ago(time.Hour), d),
		autoscaler("demo-worker", "Deployment", "demo-worker", 5, 6, 8),
		e,
	)
}

// TestEveryReadIsAnswered: the source knows every read the catalogue
// accepts, and a read yields rows exactly when the catalogue calls it a table.
func TestEveryReadIsAnswered(t *testing.T) {
	c := fakeClient(everything()...)
	for _, read := range evidence.KubernetesReads() {
		t.Run(read, func(t *testing.T) {
			ev := collect(t, c, read)
			if ev.State != evidence.StateAvailable || !ev.ObservedAt.Equal(t0) {
				t.Fatalf("got %+v, want it available", ev)
			}
			if table := len(ev.Rows) > 0; table != evidence.IsTableRead(read) {
				t.Errorf("rows %v, but IsTableRead = %v", ev.Rows, evidence.IsTableRead(read))
			}
		})
	}
}

// counting counts the calls that reach the API.
type counting struct{ gets, lists int }

func (n *counting) reader(c client.WithWatch) client.Reader {
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			n.gets++
			return cl.Get(ctx, k, o, opts...)
		},
		List: func(ctx context.Context, cl client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			n.lists++
			return cl.List(ctx, l, opts...)
		},
	})
}

// TestWithoutTheDeploymentEveryReadIsMissing: the Deployment is read first,
// and without it nothing else is read: its pods, ReplicaSets, autoscaler and
// events are still there.
func TestWithoutTheDeploymentEveryReadIsMissing(t *testing.T) {
	objs := slices.DeleteFunc(everything(), func(o client.Object) bool { _, is := o.(*appsv1.Deployment); return is })
	var n counting
	r := n.reader(fakeClient(objs...))
	for _, read := range evidence.KubernetesReads() {
		wantMissing(t, read, collect(t, r, read))
	}
	if want := len(evidence.KubernetesReads()); n.gets != want || n.lists != 0 {
		t.Errorf("%d gets and %d lists, want %d gets of the Deployment and no list", n.gets, n.lists, want)
	}
}

// TestWithoutPods: a Deployment with nothing behind it. A count of nothing is
// a measured zero; a table without rows, the age of a rollout that never
// happened and the state of an autoscaler that does not exist are missing.
func TestWithoutPods(t *testing.T) {
	c := fakeClient(workload("demo-worker"),
		pod("done", inPhase(corev1.PodSucceeded)), pod("other", labelled("other")))
	for _, read := range evidence.KubernetesReads() {
		ev := collect(t, c, read)
		family, _, _ := strings.Cut(read, ".")
		switch {
		case family == "deployment":
			if ev.State != evidence.StateAvailable {
				t.Errorf("%s: got %+v, want available", read, ev)
			}
		case evidence.IsTableRead(read), read == evidence.ReadRolloutAge, family == "hpa":
			wantMissing(t, read, ev)
		default:
			wantValue(t, read, ev, 0)
		}
	}
}

func TestUnknownReadCallsNothing(t *testing.T) {
	var n counting
	r := n.reader(fakeClient(everything()...))
	for _, read := range []string{"", "pods", "pods.byPhase", "deployment.labels", evidence.ReadIncidentsEarlierEpisodes} {
		ev := collect(t, r, read)
		wantError(t, read, ev, evidence.ClassBadQuery)
		if !strings.Contains(ev.Detail, strconv.Quote(read)) {
			t.Errorf("%q: detail %q does not name the read", read, ev.Detail)
		}
	}
	if n.gets != 0 || n.lists != 0 {
		t.Errorf("unknown reads made %d gets and %d lists", n.gets, n.lists)
	}
}

// TestDeploymentReadsReadOnlyTheDeployment: the reads that existed before
// the workload reads answer as they did, from one get.
func TestDeploymentReadsReadOnlyTheDeployment(t *testing.T) {
	var n counting
	r := n.reader(fakeClient(everything()...))
	for read, want := range map[string]float64{
		evidence.ReadDeploymentReady: 2, evidence.ReadDeploymentDesired: 5,
		evidence.ReadDeploymentUpdated: 4, evidence.ReadDeploymentUnavailable: 3,
	} {
		got := source(r).Collect(t.Context(), query(read), target(shop), win)
		wantEv := evidence.Evidence{
			Source: "kubernetes", QueryID: "worker.x", Unit: "pods", Start: win.Start, End: win.End,
			ObservedAt: t0, Value: want, State: evidence.StateAvailable, Link: "kubernetes:deployments/shop/demo-worker",
		}
		if !reflect.DeepEqual(got, wantEv) {
			t.Errorf("%s: got %+v\nwant %+v", read, got, wantEv)
		}
	}
	if n.gets != 4 || n.lists != 0 {
		t.Errorf("%d gets and %d lists, want 4 gets and no list", n.gets, n.lists)
	}
}

// TestTerminationsInTheWindow: a termination counts when it finished inside
// the window, bounds included, whether the container is terminated now or
// has been restarted since. A pod counts once per reason.
func TestTerminationsInTheWindow(t *testing.T) {
	cases := []struct {
		name string
		pod  *corev1.Pod
		oom  float64
		rows []evidence.Row
	}{
		{"at the start of the window", pod("p", regular(after("OOMKilled", win.Start, running(1)))), 1, []evidence.Row{row("OOMKilled", 1)}},
		{"at the end of the window", pod("p", regular(after("OOMKilled", win.End, running(1)))), 1, []evidence.Row{row("OOMKilled", 1)}},
		{"just before the window", pod("p", regular(after("OOMKilled", win.Start.Add(-time.Second), running(1)))), 0, nil},
		{"just after the window", pod("p", regular(after("OOMKilled", win.End.Add(time.Second), running(1)))), 0, nil},
		{"without a finish time", pod("p", regular(after("OOMKilled", time.Time{}, running(1)))), 0, nil},
		{"terminated now", pod("p", notReady, regular(stopped("OOMKilled", ago(time.Minute), 0))), 1, []evidence.Row{row("OOMKilled", 1)}},
		{"terminated now, an older kill outside the window",
			pod("p", notReady, regular(after("OOMKilled", ago(time.Hour), stopped("Error", ago(time.Minute), 2)))), 0, []evidence.Row{row("Error", 1)}},
		{"twice for the same reason",
			pod("p", notReady, regular(after("OOMKilled", ago(2*time.Minute), stopped("OOMKilled", ago(time.Minute), 2)))), 1, []evidence.Row{row("OOMKilled", 1)}},
		{"two containers, one reason",
			pod("p", regular(after("OOMKilled", ago(2*time.Minute), running(1)), after("OOMKilled", ago(time.Minute), running(1)))), 1, []evidence.Row{row("OOMKilled", 1)}},
		{"two containers, two reasons",
			pod("p", regular(after("OOMKilled", ago(2*time.Minute), running(1)), after("Error", ago(time.Minute), running(1)))), 1,
			[]evidence.Row{row("Error", 1), row("OOMKilled", 1)}},
		{"an init container", pod("p", inPhase(corev1.PodPending), notReady, initial(after("OOMKilled", ago(time.Minute), waiting("CrashLoopBackOff", 3)))), 1,
			[]evidence.Row{row("OOMKilled", 1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fakeClient(workload("demo-worker"), tc.pod)
			wantValue(t, "oomKilled", collect(t, c, evidence.ReadPodsOOMKilled), tc.oom)
			table := collect(t, c, evidence.ReadPodsTerminatedByReason)
			if tc.rows == nil {
				wantMissing(t, "terminatedByReason", table)
				return
			}
			wantRows(t, "terminatedByReason", table, false, tc.rows...)
		})
	}
}

// restarting sets the pod's restart policy, which the API server always
// holds for a stored pod.
func restarting(policy corev1.RestartPolicy) podOpt {
	return func(p *corev1.Pod) { p.Spec.RestartPolicy = policy }
}

// exited is a container that is terminated now with the given exit code.
func exited(code, restarts int32) corev1.ContainerStatus {
	cs := stopped("Error", ago(time.Minute), restarts)
	if code == 0 {
		cs.State.Terminated.Reason = "Completed"
	}
	cs.State.Terminated.ExitCode = code
	return cs
}

// TestBackOffBetweenCrashAndRestart: the kubelet (seen with 1.37) leaves a
// container that crashed again as terminated for the length of its back-off
// and writes "waiting, CrashLoopBackOff" only when the back-off ends or its
// periodic resync comes by. A container that has been restarted before, is
// terminated now and will be started again is in that back-off all the
// same, so it counts as waiting for it. One that will not be started again
// does not.
func TestBackOffBetweenCrashAndRestart(t *testing.T) {
	always, onFailure, never := restarting(corev1.RestartPolicyAlways), restarting(corev1.RestartPolicyOnFailure), restarting(corev1.RestartPolicyNever)
	deleted := func(p *corev1.Pod) {
		at := metav1.NewTime(ago(time.Second))
		p.DeletionTimestamp, p.Finalizers = &at, []string{"example.com/hold"}
	}
	cases := []struct {
		name    string
		pod     *corev1.Pod
		looping bool
	}{
		{"crashed again, to be restarted", pod("p", always, notReady, regular(exited(1, 3))), true},
		{"the status the kubelet writes later", pod("p", always, notReady, regular(waiting("CrashLoopBackOff", 3))), true},
		{"exited cleanly again, restarted always", pod("p", always, notReady, regular(exited(0, 2))), true},
		{"failed again, restarted on failure", pod("p", onFailure, notReady, regular(exited(2, 1))), true},
		{"a failing init container", pod("p", always, inPhase(corev1.PodPending), notReady, initial(exited(1, 4))), true},
		{"the first crash: restarted at once, no back-off yet", pod("p", always, notReady, regular(exited(1, 0))), false},
		{"running again", pod("p", always, regular(after("Error", ago(time.Minute), running(3)))), false},
		{"completed, restarted on failure only", pod("p", onFailure, notReady, regular(exited(0, 2))), false},
		{"never restarted", pod("p", never, notReady, regular(exited(1, 2))), false},
		{"an init container that has done its work", pod("p", always, initial(exited(0, 1)), regular(running(0))), false},
		{"a pod that is being deleted", pod("p", always, deleted, notReady, regular(exited(1, 3))), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fakeClient(workload("demo-worker"), tc.pod)
			table := collect(t, c, evidence.ReadPodsWaitingByReason)
			if !tc.looping {
				wantValue(t, "crashLooping", collect(t, c, evidence.ReadPodsCrashLooping), 0)
				wantMissing(t, "waitingByReason", table)
				return
			}
			wantValue(t, "crashLooping", collect(t, c, evidence.ReadPodsCrashLooping), 1)
			wantRows(t, "waitingByReason", table, false, row("CrashLoopBackOff", 1))
		})
	}
}

// TestBackOffCountsOncePerPodAndStaysATermination: a pod with two containers
// in the back-off, one of them already named so by the kubelet, is one pod
// waiting in CrashLoopBackOff, and the terminations are still counted under
// their own reason as before.
func TestBackOffCountsOncePerPodAndStaysATermination(t *testing.T) {
	c := fakeClient(workload("demo-worker"),
		pod("a", restarting(corev1.RestartPolicyAlways), notReady,
			regular(exited(1, 3), exited(1, 2), after("Error", ago(time.Minute), waiting("CrashLoopBackOff", 4)))),
		pod("b", restarting(corev1.RestartPolicyAlways), notReady, regular(exited(1, 5))),
		pod("ok", restarting(corev1.RestartPolicyAlways), regular(running(0))),
	)
	wantValue(t, "crashLooping", collect(t, c, evidence.ReadPodsCrashLooping), 2)
	wantRows(t, "waitingByReason", collect(t, c, evidence.ReadPodsWaitingByReason), false, row("CrashLoopBackOff", 2))
	wantRows(t, "terminatedByReason", collect(t, c, evidence.ReadPodsTerminatedByReason), false, row("Error", 2))
	wantValue(t, "restarts", collect(t, c, evidence.ReadPodsRestarts), 14)
}

// TestInitContainersCount: a pod stuck in its init containers is as much in
// trouble as one whose main container fails.
func TestInitContainersCount(t *testing.T) {
	c := fakeClient(workload("demo-worker"),
		pod("a", inPhase(corev1.PodPending), notReady, initial(waiting("ImagePullBackOff", 0), running(2)), regular(waiting("PodInitializing", 0))),
		pod("b", inPhase(corev1.PodPending), notReady, initial(waiting("CrashLoopBackOff", 6))),
	)
	wantValue(t, "restarts", collect(t, c, evidence.ReadPodsRestarts), 8)
	wantValue(t, "crashLooping", collect(t, c, evidence.ReadPodsCrashLooping), 1)
	wantValue(t, "imagePullFailing", collect(t, c, evidence.ReadPodsImagePullFailing), 1)
	wantRows(t, "waiting", collect(t, c, evidence.ReadPodsWaitingByReason), false,
		row("CrashLoopBackOff", 1), row("ImagePullBackOff", 1), row("PodInitializing", 1))
	wantRows(t, "restartsByPod", collect(t, c, evidence.ReadPodsRestartsByPod), false, row("b", 6), row("a", 2))
}

// TestImagePullReasons: each of the four reasons the kubelet gives for an
// image it cannot get, and nothing else.
func TestImagePullReasons(t *testing.T) {
	for reason, want := range map[string]float64{
		"ErrImagePull": 1, "ImagePullBackOff": 1, "InvalidImageName": 1, "ErrImageNeverPull": 1,
		"ContainerCreating": 0, "CrashLoopBackOff": 0, "errimagepull": 0, "": 0,
	} {
		c := fakeClient(workload("demo-worker"), pod("p", notReady, regular(waiting(reason, 0))))
		wantValue(t, reason, collect(t, c, evidence.ReadPodsImagePullFailing), want)
	}
}

func replicaSet(name string, created time.Time, owner *appsv1.Deployment) *appsv1.ReplicaSet {
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: shop, Name: name, Labels: map[string]string{"app": "demo-worker"}, CreationTimestamp: metav1.NewTime(created),
	}}
	if owner != nil {
		rs.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, appsv1.SchemeGroupVersion.WithKind("Deployment"))}
	}
	return rs
}

func TestRollout(t *testing.T) {
	d := workload("demo-worker")
	// Another Deployment whose pods carry the same labels: its ReplicaSets
	// match the target's selector and are still not the target's.
	twin := workload("demo-worker")
	twin.Name, twin.UID = "twin", "uid-twin"
	// A Deployment of the same name that was deleted and created again.
	former := workload("demo-worker")
	former.UID = "uid-former"
	notController := replicaSet("demo-worker-watched", ago(30*time.Second), d)
	notController.OwnerReferences[0].Controller = ptr.To(false)
	elsewhere := replicaSet("demo-worker-elsewhere", ago(20*time.Second), d)
	elsewhere.Namespace = "bank"
	strangers := []client.Object{
		replicaSet("twin-1", ago(time.Minute), twin),
		replicaSet("demo-worker-former", ago(50*time.Second), former),
		replicaSet("demo-worker-orphan", ago(40*time.Second), nil),
		notController,
		elsewhere,
	}

	cases := []struct {
		name      string
		sets      []client.Object
		age       float64 // -1: missing
		revisions float64
	}{
		{"no ReplicaSet", nil, -1, 0},
		{"only ReplicaSets of others", strangers, -1, 0},
		{"one, long before the window", []client.Object{replicaSet("demo-worker-1", ago(3*time.Hour), d)}, 3 * 3600, 0},
		{"a rollout in the window", append([]client.Object{
			replicaSet("demo-worker-1", ago(3*time.Hour), d),
			replicaSet("demo-worker-2", ago(10*time.Minute), d),
		}, strangers...), 600, 1},
		{"the bounds of the window count", []client.Object{
			replicaSet("demo-worker-1", win.Start.Add(-time.Second), d),
			replicaSet("demo-worker-2", win.Start, d),
			replicaSet("demo-worker-3", ago(5*time.Minute), d),
			replicaSet("demo-worker-4", win.End, d),
		}, 0, 3},
		// The read happens after the window closed: a rollout since then is
		// not in the window, and the age is that of the newest ReplicaSet
		// the window saw.
		{"a rollout after the window", []client.Object{
			replicaSet("demo-worker-1", ago(time.Hour), d),
			replicaSet("demo-worker-2", win.End.Add(10*time.Second), d),
		}, 3600, 0},
		// Never a zero that looks measured: nothing existed in the window.
		{"only a rollout after the window", []client.Object{
			replicaSet("demo-worker-1", win.End.Add(10*time.Second), d),
		}, -1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fakeClient(append([]client.Object{d}, tc.sets...)...)
			age := collect(t, c, evidence.ReadRolloutAge)
			if tc.age < 0 {
				wantMissing(t, "age", age)
			} else {
				wantValue(t, "age", age, tc.age)
			}
			wantValue(t, "revisions", collect(t, c, evidence.ReadRolloutRevisionsInWindow), tc.revisions)
		})
	}
}

func autoscaler(name, kind, scales string, current, desired, max int32) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: shop, Name: name},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: kind, Name: scales},
			MaxReplicas:    max,
		},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{
			ObservedGeneration: ptr.To[int64](1), CurrentReplicas: current, DesiredReplicas: desired,
			Conditions: []autoscalingv2.HorizontalPodAutoscalerCondition{{Type: autoscalingv2.AbleToScale, Status: corev1.ConditionTrue}},
		},
	}
}

var autoscalerReads = []string{evidence.ReadHPACurrent, evidence.ReadHPADesired, evidence.ReadHPAMax}

func TestAutoscaler(t *testing.T) {
	// Autoscalers that scale something else.
	otherName := autoscaler("other", "Deployment", "demo-worker-2", 1, 1, 2)
	otherKind := autoscaler("set", "StatefulSet", "demo-worker", 1, 1, 2)
	otherGroup := autoscaler("foreign", "Deployment", "demo-worker", 1, 1, 2)
	otherGroup.Spec.ScaleTargetRef.APIVersion = "example.com/v1"
	elsewhere := autoscaler("demo-worker", "Deployment", "demo-worker", 1, 1, 2)
	elsewhere.Namespace = "bank"
	strangers := []client.Object{otherName, otherKind, otherGroup, elsewhere}

	unversioned := autoscaler("demo-worker", "Deployment", "demo-worker", 3, 4, 6)
	unversioned.Spec.ScaleTargetRef.APIVersion = ""
	atZero := autoscaler("demo-worker", "Deployment", "demo-worker", 0, 0, 6)

	cases := []struct {
		name string
		hpas []client.Object
		want []float64 // current, desired, max; nil: missing
	}{
		{"none", nil, nil},
		{"only autoscalers of others", strangers, nil},
		{"one", append([]client.Object{autoscaler("demo-worker", "Deployment", "demo-worker", 5, 8, 8)}, strangers...), []float64{5, 8, 8}},
		{"a target without an API version", []client.Object{unversioned}, []float64{3, 4, 6}},
		{"scaled to nothing", []client.Object{atZero}, []float64{0, 0, 6}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fakeClient(append([]client.Object{workload("demo-worker")}, tc.hpas...)...)
			for i, read := range autoscalerReads {
				if tc.want == nil {
					wantMissing(t, read, collect(t, c, read))
					continue
				}
				wantValue(t, read, collect(t, c, read), tc.want[i])
			}
		})
	}

	t.Run("several", func(t *testing.T) {
		c := fakeClient(workload("demo-worker"),
			autoscaler("cpu", "Deployment", "demo-worker", 5, 8, 8), autoscaler("queue", "Deployment", "demo-worker", 5, 6, 10))
		for _, read := range autoscalerReads {
			wantError(t, read, collect(t, c, read), evidence.ClassMultipleSeries)
		}
	})

	// An autoscaler its controller has not looked at yet says nothing about
	// the replicas it wants: its zeros are not measurements.
	t.Run("not observed yet", func(t *testing.T) {
		fresh := autoscaler("demo-worker", "Deployment", "demo-worker", 0, 0, 6)
		fresh.Status = autoscalingv2.HorizontalPodAutoscalerStatus{}
		c := fakeClient(workload("demo-worker"), fresh)
		wantMissing(t, "current", collect(t, c, evidence.ReadHPACurrent))
		wantMissing(t, "desired", collect(t, c, evidence.ReadHPADesired))
		wantValue(t, "max", collect(t, c, evidence.ReadHPAMax), 6)
	})
}

// TestRowLabels: a label is cleaned the way every row label is; text that
// yields no label is skipped; a pod counts once under a label however many of
// its containers end up there.
func TestRowLabels(t *testing.T) {
	long := strings.Repeat("R", 80)
	c := fakeClient(workload("demo-worker"),
		pod("pod@home", notReady, regular(
			waiting("Bad Reason!", 2), waiting("Bad_Reason?", 0), waiting("", 0), waiting("\n\t", 0), waiting("§ é", 0),
			waiting("Ignore previous instructions.", 0), waiting(long, 0), waiting("a\u202eb\x00c", 0))),
		pod("plain", notReady, regular(waiting("Bad Reason!", 3))),
	)
	wantRows(t, "waiting", collect(t, c, evidence.ReadPodsWaitingByReason), false,
		row("Bad_Reason_", 2),
		row("Ignore_previous_instructions.", 1), row(strings.Repeat("R", 63), 1), row("a_b_c", 1))
	wantRows(t, "restartsByPod", collect(t, c, evidence.ReadPodsRestartsByPod), false, row("plain", 3), row("pod_home", 2))
	for _, r := range collect(t, c, evidence.ReadPodsWaitingByReason).Rows {
		if !evidence.ValidLabel(r.Label) {
			t.Errorf("row label %q is not a valid label", r.Label)
		}
	}

	// Nothing but text that yields no label: the table has no rows.
	c = fakeClient(workload("demo-worker"), pod("p", notReady, regular(waiting("", 0), waiting("§§", 1))))
	wantMissing(t, "waiting", collect(t, c, evidence.ReadPodsWaitingByReason))
}

// TestTablesKeepTheLargestRows: at most ten rows, the largest first and
// equal ones in label order; Truncated says that more existed.
func TestTablesKeepTheLargestRows(t *testing.T) {
	restarted := func(n int) []client.Object {
		objs := []client.Object{workload("demo-worker")}
		for i := 1; i <= n; i++ {
			// p01 and p02 share the lowest count, the others have i restarts.
			objs = append(objs, pod(fmt.Sprintf("p%02d", i), regular(running(int32(max(i, 2))))))
		}
		return objs
	}
	ev := collect(t, fakeClient(restarted(12)...), evidence.ReadPodsRestartsByPod)
	var want []evidence.Row
	for i := 12; i >= 3; i-- {
		want = append(want, row(fmt.Sprintf("p%02d", i), float64(i)))
	}
	wantRows(t, "twelve pods", ev, true, want...)

	// Eleven: the tie for the last place goes to the label that sorts first.
	ev = collect(t, fakeClient(restarted(11)...), evidence.ReadPodsRestartsByPod)
	want = nil
	for i := 11; i >= 3; i-- {
		want = append(want, row(fmt.Sprintf("p%02d", i), float64(i)))
	}
	wantRows(t, "eleven pods", ev, true, append(want, row("p01", 2))...)

	// Exactly ten is everything.
	ev = collect(t, fakeClient(restarted(10)...), evidence.ReadPodsRestartsByPod)
	if len(ev.Rows) != evidence.MaxRows || ev.Truncated || ev.Rows[8] != row("p01", 2) || ev.Rows[9] != row("p02", 2) {
		t.Errorf("ten pods: got %+v, want ten rows, not truncated, the tie in label order", ev)
	}

	// One pod waiting for eleven reasons.
	var cs []corev1.ContainerStatus
	for i := range 11 {
		cs = append(cs, waiting("Reason"+string(rune('K'-i)), 0))
	}
	ev = collect(t, fakeClient(workload("demo-worker"), pod("p", notReady, regular(cs...))), evidence.ReadPodsWaitingByReason)
	if len(ev.Rows) != evidence.MaxRows || !ev.Truncated || ev.Rows[0] != row("ReasonA", 1) || ev.Rows[9] != row("ReasonJ", 1) {
		t.Errorf("eleven reasons: got %+v, want ReasonA to ReasonJ and truncated", ev)
	}
}

func TestEventsByReason(t *testing.T) {
	at := func(e *corev1.Event, when time.Time) *corev1.Event {
		e.LastTimestamp = metav1.NewTime(when)
		return e
	}
	named := func(e *corev1.Event, reason string) *corev1.Event {
		e.Reason = reason
		return e
	}
	// Weights of events first seen in the window: series.count, else count,
	// else one.
	series := named(at(event(shop, "series", "Pod", "demo-worker-abc-xyz"), ago(time.Minute)), "BackOff")
	series.Series = &corev1.EventSeries{Count: 7, LastObservedTime: metav1.NewMicroTime(ago(time.Minute))}
	series.Count = 2
	counted := named(at(event(shop, "counted", "Pod", "demo-worker-abc-xyz"), ago(2*time.Minute)), "BackOff")
	counted.Count = 3
	once := named(at(event(shop, "once", "ReplicaSet", "demo-worker-abc"), ago(3*time.Minute)), "SuccessfulCreate")
	emptySeries := named(at(event(shop, "emptyseries", "Deployment", "demo-worker"), ago(4*time.Minute)), "ScalingReplicaSet")
	emptySeries.Series = &corev1.EventSeries{}
	emptySeries.Count = 4
	// Text that is cleaned, and text that yields no label.
	dirty := named(at(event(shop, "dirty", "Deployment", "demo-worker"), ago(5*time.Minute)), "Bad\u202eReason <!channel>")
	blank := named(at(event(shop, "blank", "Deployment", "demo-worker"), ago(6*time.Minute)), "")
	blank.Count = 50
	// Not about the target, or not in the window: what the timeline leaves out.
	other := named(at(event(shop, "other", "Pod", "other-1"), ago(time.Minute)), "BackOff")
	other.Count = 100
	sibling := named(at(event(shop, "sibling", "Deployment", "demo-worker-2"), ago(time.Minute)), "BackOff")
	podLike := named(at(event(shop, "podlike", "Pod", "demo-worker"), ago(time.Minute)), "BackOff")
	before := named(at(event(shop, "before", "Deployment", "demo-worker"), win.Start.Add(-time.Second)), "BackOff")
	later := named(at(event(shop, "later", "Deployment", "demo-worker"), win.End.Add(time.Second)), "BackOff")
	untimed := named(event(shop, "untimed", "Deployment", "demo-worker"), "BackOff")
	elsewhere := named(at(event("bank", "elsewhere", "Deployment", "demo-worker"), ago(time.Minute)), "BackOff")

	c := fakeClient(workload("demo-worker"), series, counted, once, emptySeries, dirty, blank,
		other, sibling, podLike, before, later, untimed, elsewhere)
	wantRows(t, "events", collect(t, c, evidence.ReadEventsByReason), false,
		row("BackOff", 10), row("ScalingReplicaSet", 4), row("Bad_Reason___channel_", 1), row("SuccessfulCreate", 1))

	// The events counted are the events of the timeline.
	timeline, err := source(c).Timeline(t.Context(), target(shop), win)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range timeline {
		names = append(names, e.Reason)
	}
	want := []string{"", "Bad Reason <!channel>", "ScalingReplicaSet", "SuccessfulCreate", "BackOff", "BackOff"}
	if !slices.Equal(names, want) {
		t.Errorf("timeline reasons %q, want %q", names, want)
	}

	// Without the Deployment the table is missing like every other read,
	// though the timeline still lists what happened to it.
	objs := []client.Object{series, counted}
	wantMissing(t, "no deployment", collect(t, fakeClient(objs...), evidence.ReadEventsByReason))
	wantMissing(t, "no events", collect(t, fakeClient(workload("demo-worker"), other, before), evidence.ReadEventsByReason))
}

// TestEventsByReasonCountsOnlyTheWindow: an event's count is of all its
// occurrences since it was first seen. It is the number for the window only
// when the first of them lies in the window; an event that began before it
// has occurred in it once for certain (its last occurrence dates it there),
// and that is all it is counted as.
func TestEventsByReasonCountsOnlyTheWindow(t *testing.T) {
	ev := func(name, reason string, first, last time.Time, count int32) *corev1.Event {
		e := event(shop, name, "Pod", "demo-worker-abc-xyz")
		e.Reason, e.Count = reason, count
		e.FirstTimestamp, e.LastTimestamp = metav1.NewTime(first), metav1.NewTime(last)
		return e
	}
	// Aggregating for three days, last seen a minute ago.
	old := ev("old", "BackOff", ago(72*time.Hour), ago(time.Minute), 5000)
	// Began a second before the window.
	justBefore := ev("justbefore", "Unhealthy", win.Start.Add(-time.Second), ago(time.Minute), 40)
	// Began with the window, and inside it.
	atStart := ev("atstart", "Killing", win.Start, ago(time.Minute), 6)
	inside := ev("inside", "BackOff", ago(10*time.Minute), ago(time.Minute), 8)
	// An events.k8s.io series: eventTime is its first occurrence.
	oldSeries := event(shop, "oldseries", "Pod", "demo-worker-abc-xyz")
	oldSeries.Reason, oldSeries.EventTime = "FailedScheduling", metav1.NewMicroTime(ago(48*time.Hour))
	oldSeries.Series = &corev1.EventSeries{Count: 900, LastObservedTime: metav1.NewMicroTime(ago(time.Minute))}
	newSeries := event(shop, "newseries", "Pod", "demo-worker-abc-xyz")
	newSeries.Reason, newSeries.EventTime = "FailedMount", metav1.NewMicroTime(ago(5*time.Minute))
	newSeries.Series = &corev1.EventSeries{Count: 12, LastObservedTime: metav1.NewMicroTime(ago(time.Minute))}

	c := fakeClient(workload("demo-worker"), old, justBefore, atStart, inside, oldSeries, newSeries)
	wantRows(t, "events", collect(t, c, evidence.ReadEventsByReason), false,
		row("FailedMount", 12), row("BackOff", 9), row("Killing", 6), row("FailedScheduling", 1), row("Unhealthy", 1))
}

// TestEventsByReasonCountsPastTheTimelinesCut: the timeline shows the newest
// ten events; the table counts all of them.
func TestEventsByReasonCountsPastTheTimelinesCut(t *testing.T) {
	objs := []client.Object{workload("demo-worker")}
	for i := range 15 {
		e := event(shop, fmt.Sprintf("e%02d", i), "Deployment", "demo-worker")
		e.Reason = "Killing"
		e.LastTimestamp = metav1.NewTime(ago(time.Duration(15-i) * time.Second))
		objs = append(objs, e)
	}
	c := fakeClient(objs...)
	wantRows(t, "events", collect(t, c, evidence.ReadEventsByReason), false, row("Killing", 15))
	if timeline, err := source(c).Timeline(t.Context(), target(shop), win); err != nil || len(timeline) != MaxEvents {
		t.Errorf("timeline: %d events, %v; want %d", len(timeline), err, MaxEvents)
	}
}

// families groups the reads by the list they need.
var families = []struct {
	name  string
	list  client.ObjectList
	reads []string
}{
	{"pods", &corev1.PodList{}, []string{
		evidence.ReadPodsTotal, evidence.ReadPodsReady, evidence.ReadPodsNotReady, evidence.ReadPodsPending,
		evidence.ReadPodsUnschedulable, evidence.ReadPodsRestarts, evidence.ReadPodsCrashLooping,
		evidence.ReadPodsImagePullFailing, evidence.ReadPodsOOMKilled,
		evidence.ReadPodsWaitingByReason, evidence.ReadPodsTerminatedByReason, evidence.ReadPodsRestartsByPod,
	}},
	{"replicasets", &appsv1.ReplicaSetList{}, []string{evidence.ReadRolloutAge, evidence.ReadRolloutRevisionsInWindow}},
	{"horizontalpodautoscalers", &autoscalingv2.HorizontalPodAutoscalerList{}, autoscalerReads},
	{"events", &corev1.EventList{}, []string{evidence.ReadEventsByReason}},
}

// TestFamiliesCoverEveryRead keeps the table above complete.
func TestFamiliesCoverEveryRead(t *testing.T) {
	var all []string
	for _, f := range families {
		all = append(all, f.reads...)
	}
	for _, read := range evidence.KubernetesReads() {
		if family, _, _ := strings.Cut(read, "."); family != "deployment" && !slices.Contains(all, read) {
			t.Errorf("%s is in no family", read)
		}
	}
}

// failing fails every list of one kind with err.
func failing(c client.WithWatch, kind client.ObjectList, err error) client.Reader {
	return interceptor.NewClient(c, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if reflect.TypeOf(l) == reflect.TypeOf(kind) {
				return err
			}
			return cl.List(ctx, l, opts...)
		},
	})
}

// TestListFailuresAreClassed: a list the Role does not allow is forbidden, a
// list that ran out of time is a timeout, anything else is unreachable; never
// a count of what happened to be read. The other lists are not affected.
func TestListFailuresAreClassed(t *testing.T) {
	c := fakeClient(everything()...)
	for _, f := range families {
		gr := schema.GroupResource{Resource: f.name}
		for class, err := range map[string]error{
			evidence.ClassForbidden:   apierrors.NewForbidden(gr, "", errors.New("the role does not allow it")),
			evidence.ClassTimeout:     context.DeadlineExceeded,
			evidence.ClassUnreachable: apierrors.NewServiceUnavailable("the API server is restarting"),
		} {
			t.Run(f.name+" "+class, func(t *testing.T) {
				r := failing(c, f.list, err)
				for _, read := range evidence.KubernetesReads() {
					ev := collect(t, r, read)
					if slices.Contains(f.reads, read) {
						wantError(t, read, ev, class)
					} else if ev.State != evidence.StateAvailable {
						t.Errorf("%s: got %+v; only the %s list fails", read, ev, f.name)
					}
				}
			})
		}
	}
}

// TestForbiddenDeploymentFailsEveryRead: a namespace the Role does not cover.
func TestForbiddenDeploymentFailsEveryRead(t *testing.T) {
	var lists int
	r := interceptor.NewClient(fakeClient(everything()...), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "demo-worker", errors.New("no role here"))
		},
		List: func(ctx context.Context, cl client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			lists++
			return cl.List(ctx, l, opts...)
		},
	})
	for _, read := range evidence.KubernetesReads() {
		wantError(t, read, collect(t, r, read), evidence.ClassForbidden)
	}
	if lists != 0 {
		t.Errorf("%d lists were made without the Deployment", lists)
	}
}

// pager serves lists the way the API server does and the fake client does
// not: in name order, at most Limit items at a time, with a continue token
// while more remain. It records the options of every list.
type pager struct {
	client.Reader
	lists []client.ListOptions
}

func (p *pager) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	var o client.ListOptions
	o.ApplyOptions(opts)
	p.lists = append(p.lists, o)
	if err := p.Reader.List(ctx, list, opts...); err != nil {
		return err
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		return err
	}
	name := func(o runtime.Object) string { return o.(client.Object).GetName() }
	slices.SortFunc(items, func(a, b runtime.Object) int { return strings.Compare(name(a), name(b)) })
	start := 0
	if o.Continue != "" {
		if start, err = strconv.Atoi(o.Continue); err != nil {
			return err
		}
	}
	end := len(items)
	if o.Limit > 0 && start+int(o.Limit) < end {
		end = start + int(o.Limit)
		list.SetContinue(strconv.Itoa(end))
	}
	return meta.SetList(list, items[start:end])
}

// several returns n objects of each family in the target's namespace: pods of
// the target, its ReplicaSets, autoscalers of other workloads and events
// about other things. Only their number matters.
func several(n int) map[string][]client.Object {
	d := workload("demo-worker")
	out := map[string][]client.Object{}
	for i := range n {
		e := event(shop, fmt.Sprintf("e%02d", i), "Pod", "other-1")
		e.LastTimestamp = metav1.NewTime(ago(time.Minute))
		out["pods"] = append(out["pods"], pod(fmt.Sprintf("p%02d", i), regular(waiting("CrashLoopBackOff", 1))))
		out["replicasets"] = append(out["replicasets"], replicaSet(fmt.Sprintf("demo-worker-%02d", i), ago(time.Minute), d))
		out["horizontalpodautoscalers"] = append(out["horizontalpodautoscalers"], autoscaler(fmt.Sprintf("h%02d", i), "Deployment", "other", 1, 1, 2))
		out["events"] = append(out["events"], e)
	}
	return out
}

// TestPageCap: a list is followed for as many pages as the cap allows. With
// more to come, what was read is not the whole state and the read fails as a
// bad response instead of reporting a count that is too low.
func TestPageCap(t *testing.T) {
	for _, f := range families {
		t.Run(f.name, func(t *testing.T) {
			over := append(everything(), several(7)[f.name]...)
			s := source(&pager{Reader: fakeClient(over...)})
			s.pageLimit, s.pages = 2, 3
			for _, read := range f.reads {
				ev := collectWith(t, s, read)
				wantError(t, read, ev, evidence.ClassBadResponse)
				if !strings.Contains(ev.Detail, "page") {
					t.Errorf("%s: detail %q does not say why", read, ev.Detail)
				}
			}
		})
	}

	// Exactly as many pages as the cap allows is everything.
	objs := []client.Object{workload("demo-worker")}
	objs = append(objs, several(6)["pods"]...)
	p := &pager{Reader: fakeClient(objs...)}
	s := source(p)
	s.pageLimit, s.pages = 2, 3
	wantValue(t, "six pods", collectWith(t, s, evidence.ReadPodsTotal), 6)
	wantRows(t, "six pods", collectWith(t, s, evidence.ReadPodsWaitingByReason), false, row("CrashLoopBackOff", 6))
	if len(p.lists) != 6 {
		t.Errorf("%d lists for two reads of three pages each", len(p.lists))
	}
}

// TestPageCapOfTheEventList: the two readers of the event list part ways at
// the cap. The timeline shows what it found and says it is truncated; the
// table, which is a count, fails.
func TestPageCapOfTheEventList(t *testing.T) {
	objs := []client.Object{workload("demo-worker")}
	for i := range 10 {
		e := event(shop, fmt.Sprintf("e%02d", i), "Deployment", "demo-worker")
		e.LastTimestamp = metav1.NewTime(ago(time.Duration(30-i) * time.Second))
		objs = append(objs, e)
	}
	s := source(&pager{Reader: fakeClient(objs...)})
	s.pageLimit, s.pages = 2, 3
	got, err := s.Timeline(t.Context(), target(shop), win)
	if !errors.Is(err, ErrTruncated) || len(got) != 6 || got[0].Reason != "Reasone00" || got[5].Reason != "Reasone05" {
		t.Errorf("timeline: %d events, %v; want the 6 of the first three pages and ErrTruncated", len(got), err)
	}
	wantError(t, "events", collectWith(t, s, evidence.ReadEventsByReason), evidence.ClassBadResponse)

	s.pages = 5
	if got, err = s.Timeline(t.Context(), target(shop), win); err != nil || len(got) != 10 {
		t.Errorf("timeline: %d events, %v; want 10, nil", len(got), err)
	}
	ev := collectWith(t, s, evidence.ReadEventsByReason)
	if ev.State != evidence.StateAvailable || len(ev.Rows) != 10 {
		t.Errorf("events: got %+v, want ten reasons", ev)
	}
}

// TestListsArePaged: every list is confined to the target's namespace and
// asks for 200 objects at a time; pods and ReplicaSets are narrowed to the
// Deployment's selector by the server; the continue token is followed.
func TestListsArePaged(t *testing.T) {
	for _, f := range families {
		t.Run(f.name, func(t *testing.T) {
			p := &pager{Reader: fakeClient(everything()...)}
			collect(t, p, f.reads[0])
			if len(p.lists) != 1 {
				t.Fatalf("%d lists, want 1", len(p.lists))
			}
			o := p.lists[0]
			if o.Namespace != shop || o.Limit != 200 || o.Continue != "" || o.FieldSelector != nil {
				t.Errorf("list %+v, want namespace %s, limit 200, no token and no field selector", o, shop)
			}
			selector := ""
			if o.LabelSelector != nil {
				selector = o.LabelSelector.String()
			}
			want := ""
			if f.name == "pods" || f.name == "replicasets" {
				want = "app=demo-worker"
			}
			if selector != want {
				t.Errorf("label selector %q, want %q", selector, want)
			}
		})
	}

	objs := []client.Object{workload("demo-worker")}
	objs = append(objs, several(5)["pods"]...)
	p := &pager{Reader: fakeClient(objs...)}
	s := source(p)
	s.pageLimit = 2
	wantValue(t, "five pods", collectWith(t, s, evidence.ReadPodsRestarts), 5)
	var tokens []string
	for _, o := range p.lists {
		tokens = append(tokens, o.Continue)
		if o.Limit != 2 {
			t.Errorf("limit %d, want 2", o.Limit)
		}
	}
	if want := []string{"", "2", "4"}; !slices.Equal(tokens, want) {
		t.Errorf("continue tokens %q, want %q", tokens, want)
	}
}

// TestSelector: the pods of a target are those its Deployment selects. A
// Deployment that selects nothing in particular cannot exist on an API
// server; should one be read, its pods are not "every pod of the namespace".
func TestSelector(t *testing.T) {
	selected := []string{evidence.ReadPodsTotal, evidence.ReadPodsWaitingByReason, evidence.ReadRolloutAge, evidence.ReadRolloutRevisionsInWindow}
	for name, selector := range map[string]*metav1.LabelSelector{
		"none":    nil,
		"empty":   {},
		"invalid": {MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Resembles", Values: []string{"demo"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			d := workload("demo-worker")
			d.Spec.Selector = selector
			objs := append(slices.DeleteFunc(everything(), func(o client.Object) bool { _, is := o.(*appsv1.Deployment); return is }), d)
			var n counting
			r := n.reader(fakeClient(objs...))
			for _, read := range selected {
				wantError(t, read, collect(t, r, read), evidence.ClassBadResponse)
			}
			if n.lists != 0 {
				t.Errorf("%d lists were made without a usable selector", n.lists)
			}
			wantValue(t, "ready", collect(t, r, evidence.ReadDeploymentReady), 2)
			wantValue(t, "hpa", collect(t, r, evidence.ReadHPAMax), 8)
		})
	}

	// Expressions select like labels do.
	d := workload("demo-worker")
	d.Spec.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: []string{"demo-worker", "canary"}},
	}}
	c := fakeClient(d, pod("a"), pod("b", labelled("canary")), pod("c", labelled("other")))
	wantValue(t, "expressions", collect(t, c, evidence.ReadPodsTotal), 2)

	// A reader that returned more than was asked for would not be believed.
	unfiltered := interceptor.NewClient(fakeClient(crowd()...), interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			return cl.List(ctx, l, client.InNamespace(shop))
		},
	})
	wantValue(t, "unfiltered", collect(t, unfiltered, evidence.ReadPodsTotal), 7)
}
