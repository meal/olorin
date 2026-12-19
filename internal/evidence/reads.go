package evidence

import "slices"

// SourceOlorin is the operator's own incident store. Only the built-in
// triage reads from it; a catalogue may not name it.
const SourceOlorin = "olorin"

// ReservedPrefix starts the IDs of the built-in triage queries. A catalogue
// may not use it.
const ReservedPrefix = "triage."

// Reads of the Kubernetes source: what a catalogue entry's `read` may name.
// Every one is about the target Deployment of the incident's service, in the
// namespace the configuration gives it. A pod of the target is a pod in that
// namespace matched by the Deployment's selector whose phase is neither
// Succeeded nor Failed.
const (
	// Deployment fields (get on apps/deployments).
	ReadDeploymentReady       = "deployment.readyReplicas"
	ReadDeploymentDesired     = "deployment.desiredReplicas"
	ReadDeploymentUpdated     = "deployment.updatedReplicas"
	ReadDeploymentUnavailable = "deployment.unavailableReplicas"

	// Pod counts (list on pods).
	ReadPodsTotal = "pods.total"
	// ReadPodsReady counts pods whose Ready condition is True.
	ReadPodsReady    = "pods.ready"
	ReadPodsNotReady = "pods.notReady"
	// ReadPodsPending counts pods in phase Pending.
	ReadPodsPending = "pods.pending"
	// ReadPodsUnschedulable counts pods whose PodScheduled condition is
	// False with reason Unschedulable.
	ReadPodsUnschedulable = "pods.unschedulable"
	// ReadPodsRestarts sums restartCount over every init and regular
	// container of the pods.
	ReadPodsRestarts = "pods.restarts"
	// ReadPodsCrashLooping counts pods with a container waiting with reason
	// CrashLoopBackOff, or in the kubelet's restart back-off without being
	// named so yet: the pod is not being deleted, the container is
	// terminated now, has been restarted before (restart count above zero)
	// and will be started again (restart policy Always, or OnFailure after
	// a non-zero exit; an init container only after a non-zero exit). The
	// kubelet writes the waiting status only late in the back-off.
	ReadPodsCrashLooping = "pods.crashLooping"
	// ReadPodsImagePullFailing counts pods with a container waiting with
	// reason ErrImagePull, ImagePullBackOff, InvalidImageName or
	// ErrImageNeverPull.
	ReadPodsImagePullFailing = "pods.imagePullFailing"
	// ReadPodsOOMKilled counts pods with a container whose last (or current)
	// termination has reason OOMKilled and finished inside the window.
	ReadPodsOOMKilled = "pods.oomKilled"

	// Rollout history (list on apps/replicasets). A ReplicaSet belongs to
	// the target when the Deployment is its controller owner.
	// ReadRolloutAge is the seconds from the creation of the newest
	// ReplicaSet to the end of the window; missing without a ReplicaSet.
	// A ReplicaSet created after the end of the window does not count.
	ReadRolloutAge = "rollout.ageSeconds"
	// ReadRolloutRevisionsInWindow counts the ReplicaSets created inside
	// the window.
	ReadRolloutRevisionsInWindow = "rollout.revisionsInWindow"

	// Autoscaler (list on autoscaling/horizontalpodautoscalers): the one
	// whose scaleTargetRef names the target Deployment. Missing when there
	// is none; an error of class multiple_series when there are several.
	ReadHPACurrent = "hpa.currentReplicas"
	ReadHPADesired = "hpa.desiredReplicas"
	ReadHPAMax     = "hpa.maxReplicas"

	// Tables. A table without rows is StateMissing.
	// ReadPodsWaitingByReason: container waiting reason → number of pods
	// with a container waiting for it, each pod once per reason. A container
	// in the restart back-off counts under CrashLoopBackOff by the rule of
	// ReadPodsCrashLooping; its termination is still counted by
	// ReadPodsTerminatedByReason.
	ReadPodsWaitingByReason = "pods.waitingByReason"
	// ReadPodsTerminatedByReason: reason of a container's last (or current)
	// termination that finished inside the window → number of pods.
	ReadPodsTerminatedByReason = "pods.terminatedByReason"
	// ReadPodsRestartsByPod: pod name → its restarts, for pods that have any.
	ReadPodsRestartsByPod = "pods.restartsByPod"
	// ReadEventsByReason: event reason → how often it occurred, for the
	// events about the target inside the window (the events the timeline
	// is built from). An event first seen inside the window counts as often
	// as it says it occurred; one first seen before the window counts once,
	// since its count is of all its occurrences. Needs list on events.
	ReadEventsByReason = "events.byReason"
)

// Reads of the operator's own incident store (SourceOlorin).
const (
	// ReadIncidentsEarlierEpisodes counts the stored Incidents of the same
	// source, alert name and service that started before this one.
	ReadIncidentsEarlierEpisodes = "incidents.earlierEpisodes"
	// ReadIncidentsFiringElsewhere counts the other Incidents of the same
	// cluster and environment that are firing and not superseded, with
	// another fingerprint.
	ReadIncidentsFiringElsewhere = "incidents.firingElsewhere"
)

// deploymentReads need only the Deployment; workloadReads need triage to be
// enabled, because the chart grants their list permissions with it.
var (
	deploymentReads = map[string]bool{
		ReadDeploymentReady: true, ReadDeploymentDesired: true,
		ReadDeploymentUpdated: true, ReadDeploymentUnavailable: true,
	}
	workloadScalarReads = map[string]bool{
		ReadPodsTotal: true, ReadPodsReady: true, ReadPodsNotReady: true, ReadPodsPending: true,
		ReadPodsUnschedulable: true, ReadPodsRestarts: true, ReadPodsCrashLooping: true,
		ReadPodsImagePullFailing: true, ReadPodsOOMKilled: true,
		ReadRolloutAge: true, ReadRolloutRevisionsInWindow: true,
		ReadHPACurrent: true, ReadHPADesired: true, ReadHPAMax: true,
	}
	workloadTableReads = map[string]bool{
		ReadPodsWaitingByReason: true, ReadPodsTerminatedByReason: true,
		ReadPodsRestartsByPod: true, ReadEventsByReason: true,
	}
)

// IsKubernetesRead reports whether read is a value a kubernetes query may
// name.
func IsKubernetesRead(read string) bool {
	return deploymentReads[read] || workloadScalarReads[read] || workloadTableReads[read]
}

// IsTableRead reports whether read yields rows: its catalogue entry must have
// shape table and no by.
func IsTableRead(read string) bool { return workloadTableReads[read] }

// IsWorkloadRead reports whether read needs more than the Deployment and so
// needs triage to be enabled (the permissions come with it). events.byReason
// is not one: the event list is always permitted.
func IsWorkloadRead(read string) bool {
	return (workloadScalarReads[read] || workloadTableReads[read]) && read != ReadEventsByReason
}

// KubernetesReads returns every read of the Kubernetes source, sorted.
func KubernetesReads() []string {
	out := make([]string, 0, len(deploymentReads)+len(workloadScalarReads)+len(workloadTableReads))
	for _, m := range []map[string]bool{deploymentReads, workloadScalarReads, workloadTableReads} {
		for r := range m {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}
