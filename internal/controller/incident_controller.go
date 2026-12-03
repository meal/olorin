// Package controller derives Incident status from what the receiver stored.
package controller

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/meal/olorin/api/v1alpha1"
)

// conflictRetry is how soon to look again after working from a stale copy.
const conflictRetry = 200 * time.Millisecond

// IncidentReconciler is the only writer of Incident status. Everything it
// writes is derived from stored objects, so a restart needs no recovery step.
type IncidentReconciler struct {
	Client client.Client
	// Retention is how long an incident stays after it became Resolved or
	// Superseded.
	Retention time.Duration
	Now       func() time.Time
}

// SetupWithManager watches Incidents. A create, a delete or a spec change of
// an Incident enqueues it and the open Incidents of the same source and
// fingerprint, because a new episode changes the phase of the earlier ones.
func (r *IncidentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("incident").
		Watches(&v1alpha1.Incident{}, handler.EnqueueRequestsFromMapFunc(r.siblings),
			builder.WithPredicates(seriesEvents())).
		Complete(r)
}

// seriesEvents passes creates and deletes, and updates only when the spec
// changed (a new generation). Status writes, the controller's own included,
// do not fan out; the controller asks for a later look through RequeueAfter.
func seriesEvents() predicate.Predicate { return predicate.GenerationChangedPredicate{} }

// siblings maps an Incident to itself and every Incident of the same series
// that is not resolved. A resolved incident's phase never depends on its
// series, so it is not enqueued for a sibling's change.
func (r *IncidentReconciler) siblings(ctx context.Context, obj client.Object) []reconcile.Request {
	reqs := []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
	list, err := r.series(ctx, obj)
	if err != nil {
		// The object itself is still enqueued; the others are reached by the
		// next event of the series or a controller restart.
		ctrl.LoggerFrom(ctx).Error(err, "listing incidents of the same series", "incident", client.ObjectKeyFromObject(obj))
		return reqs
	}
	for i := range list {
		if list[i].Name != obj.GetName() && list[i].Spec.State != v1alpha1.StateResolved {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list[i])})
		}
	}
	return reqs
}

// series lists the Incidents that share obj's source and fingerprint labels.
func (r *IncidentReconciler) series(ctx context.Context, obj client.Object) ([]v1alpha1.Incident, error) {
	labels := obj.GetLabels()
	source, fp := labels[v1alpha1.LabelSource], labels[v1alpha1.LabelFingerprint]
	if source == "" || fp == "" {
		return nil, nil
	}
	var list v1alpha1.IncidentList
	err := r.Client.List(ctx, &list, client.InNamespace(obj.GetNamespace()), client.MatchingLabels{
		v1alpha1.LabelSource:      source,
		v1alpha1.LabelFingerprint: fp,
	})
	return list.Items, err
}

// Reconcile derives the phase and conditions of one Incident and deletes it
// once it has been terminal for the retention period.
func (r *IncidentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var inc v1alpha1.Incident
	if err := r.Client.Get(ctx, req.NamespacedName, &inc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !inc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	siblings, err := r.series(ctx, &inc)
	if err != nil {
		return ctrl.Result{}, err
	}
	superseded := false
	for i := range siblings {
		if siblings[i].UID != inc.UID && siblings[i].Spec.StartsAt.After(inc.Spec.StartsAt.Time) {
			superseded = true
			break
		}
	}

	// Superseded is final: it survives the later episode being deleted, and
	// keeps its original transition time. Only a resolution overrides it.
	if c := meta.FindStatusCondition(inc.Status.Conditions, v1alpha1.ConditionSuperseded); c != nil && c.Status == metav1.ConditionTrue {
		superseded = true
	}

	if r.setStatus(&inc, superseded) {
		if err := r.Client.Status().Update(ctx, &inc); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			if apierrors.IsConflict(err) {
				// Stale copy; the event for the newer version re-enqueues it.
				return ctrl.Result{RequeueAfter: conflictRetry}, nil
			}
			return ctrl.Result{}, err
		}
	}
	return r.retain(ctx, &inc)
}

// setStatus writes the derived phase, conditions and observedGeneration into
// inc and reports whether anything changed.
func (r *IncidentReconciler) setStatus(inc *v1alpha1.Incident, superseded bool) bool {
	old := inc.Status.DeepCopy()
	now := metav1.NewTime(r.Now())

	resolved := metav1.Condition{
		Type: v1alpha1.ConditionResolved, Status: metav1.ConditionFalse, LastTransitionTime: now,
		Reason: "NotResolved", Message: "the sender has not reported this episode resolved",
	}
	sup := metav1.Condition{
		Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionFalse, LastTransitionTime: now,
		Reason: "NoLaterEpisode", Message: "no later episode of this alert exists",
	}
	switch {
	case inc.Spec.State == v1alpha1.StateResolved:
		inc.Status.Phase = v1alpha1.PhaseResolved
		resolved.Status, resolved.Reason = metav1.ConditionTrue, "AlertResolved"
		resolved.Message = "the sender reported this episode resolved"
		sup.Reason, sup.Message = "Resolved", "the episode is resolved; resolution takes precedence"
	case superseded:
		inc.Status.Phase = v1alpha1.PhaseSuperseded
		sup.Status, sup.Reason = metav1.ConditionTrue, "LaterEpisode"
		sup.Message = "a later episode of this alert exists and no resolution was delivered"
	default:
		inc.Status.Phase = v1alpha1.PhaseFiring
	}
	meta.SetStatusCondition(&inc.Status.Conditions, resolved)
	meta.SetStatusCondition(&inc.Status.Conditions, sup)
	inc.Status.ObservedGeneration = inc.Generation
	return !statusEqual(old, &inc.Status)
}

func statusEqual(a, b *v1alpha1.IncidentStatus) bool {
	if a.Phase != b.Phase || a.ObservedGeneration != b.ObservedGeneration || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason || x.Message != y.Message ||
			x.ObservedGeneration != y.ObservedGeneration || !x.LastTransitionTime.Equal(&y.LastTransitionTime) {
			return false
		}
	}
	return true
}

// retain deletes inc when its terminal condition has held for Retention, and
// otherwise asks to be reconciled when it will have.
func (r *IncidentReconciler) retain(ctx context.Context, inc *v1alpha1.Incident) (ctrl.Result, error) {
	since, ok := terminalSince(inc)
	if !ok {
		return ctrl.Result{}, nil
	}
	if remaining := r.Retention - r.Now().Sub(since); remaining > 0 {
		return ctrl.Result{RequeueAfter: remaining}, nil
	}
	// The preconditions make the delete fail if the object changed since it
	// was read, so a stale copy never deletes a live incident.
	uid, rv := inc.UID, inc.ResourceVersion
	err := r.Client.Delete(ctx, inc, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	switch {
	case err == nil || apierrors.IsNotFound(err):
		return ctrl.Result{}, nil
	case apierrors.IsConflict(err):
		return ctrl.Result{RequeueAfter: conflictRetry}, nil
	}
	return ctrl.Result{}, fmt.Errorf("delete %s: %w", types.NamespacedName{Namespace: inc.Namespace, Name: inc.Name}, err)
}

// terminalSince returns when inc's Resolved or Superseded condition became true.
func terminalSince(inc *v1alpha1.Incident) (time.Time, bool) {
	for _, typ := range []string{v1alpha1.ConditionResolved, v1alpha1.ConditionSuperseded} {
		if c := meta.FindStatusCondition(inc.Status.Conditions, typ); c != nil && c.Status == metav1.ConditionTrue {
			return c.LastTransitionTime.Time, true
		}
	}
	return time.Time{}, false
}
