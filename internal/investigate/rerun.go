package investigate

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	"github.com/meal/olorin/api/v1alpha1"
)

// Results of a request for another investigation, as
// olorin_investigation_reruns_total counts them.
const (
	rerunStarted = "started"
	rerunLimit   = "limit"
	rerunInvalid = "invalid"
)

// runStep is what the controller does with an Incident next.
type runStep struct {
	// run: investigate now. rerun: an investigation is stored and is
	// replaced.
	run, rerun bool
	// request is the annotation value the investigation answers; empty when
	// the annotation is absent or not a token.
	request string
	// refused is rerunLimit or rerunInvalid when the annotation asks for
	// something that is not done; empty otherwise. A first investigation
	// runs all the same.
	refused string
}

// nextStep decides from the Incident alone. Only a firing Incident that no
// later episode has superseded is investigated (an absent Superseded
// condition counts as not superseded): once when it has no investigation,
// and again when its reinvestigate annotation holds a token the stored
// investigation has not answered and fewer than
// v1alpha1.MaxInvestigationRuns runs were made. A value equal to the stored
// request is no request, whatever else is true.
func nextStep(inc *v1alpha1.Incident) runStep {
	if !investigable(inc) {
		return runStep{}
	}
	asked := inc.Annotations[v1alpha1.AnnotationReinvestigate]
	inv := inc.Status.Investigation
	switch {
	case inv == nil && asked == "":
		return runStep{run: true}
	case inv == nil && !validRequest(asked):
		return runStep{run: true, refused: rerunInvalid}
	case inv == nil:
		// The first investigation answers the value, so it is not run twice.
		return runStep{run: true, request: asked}
	case asked == "" || asked == inv.Request:
		return runStep{}
	case !validRequest(asked):
		return runStep{refused: rerunInvalid}
	case RunOf(inv) >= v1alpha1.MaxInvestigationRuns:
		return runStep{refused: rerunLimit}
	}
	return runStep{run: true, rerun: true, request: asked}
}

// investigable reports whether inc is firing and no later episode has
// superseded it.
func investigable(inc *v1alpha1.Incident) bool {
	return inc.Spec.State == v1alpha1.StateFiring &&
		!meta.IsStatusConditionTrue(inc.Status.Conditions, v1alpha1.ConditionSuperseded)
}

// pending reports whether inc needs an investigation now: its first, or
// another one that was asked for.
func pending(inc *v1alpha1.Incident) bool { return nextStep(inc).run }

// validRequest reports whether s is a reinvestigate token: 1 to
// v1alpha1.MaxRequestLength printable ASCII characters, none a space. The
// value comes from whoever may annotate the Incident and is stored in its
// status, so nothing else is taken.
func validRequest(s string) bool {
	if s == "" || len(s) > v1alpha1.MaxRequestLength {
		return false
	}
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// prunedField names the first field of sent that the API server did not store: its
// Incident CRD predates the field and pruned it from a successful write. It
// returns "" when everything checked came back. A re-run whose number or
// request were pruned would be asked for again on every event, which is why
// Reconciler.probe puts the same question before a re-run is made.
func prunedField(sent, stored *v1alpha1.Investigation) string {
	switch {
	case sent.Triage != nil && stored.Triage == nil:
		return "triage"
	case sent.Run != stored.Run:
		return "run"
	case sent.Request != stored.Request:
		return "request"
	}
	return ""
}

// refusedRequest is a refused request that has been logged and counted.
type refusedRequest struct {
	uid   types.UID
	asked string
}

// refuse remembers that the value asked for on this Incident was refused and
// reports whether that is news: every later event of the Incident shows the
// same annotation, and it is logged and counted once. A restart forgets.
func (r *Reconciler) refuse(key types.NamespacedName, uid types.UID, asked string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := refusedRequest{uid: uid, asked: asked}
	if r.refused[key] == now {
		return false
	}
	if r.refused == nil {
		r.refused = map[types.NamespacedName]refusedRequest{}
	}
	r.refused[key] = now
	return true
}

// wasRefused reports whether refuse has seen this value on this Incident.
func (r *Reconciler) wasRefused(key types.NamespacedName, uid types.UID, asked string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refused[key] == refusedRequest{uid: uid, asked: asked}
}

// forget drops what is remembered about an Incident that is gone.
func (r *Reconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.refused, key)
	delete(r.incomplete, key)
}

// lostTriage remembers that the investigation just stored for this Incident
// came back without its triage.
func (r *Reconciler) lostTriage(key types.NamespacedName, uid types.UID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.incomplete == nil {
		r.incomplete = map[types.NamespacedName]types.UID{}
	}
	r.incomplete[key] = uid
}

// foundTriage drops that memory: an investigation was stored whole.
func (r *Reconciler) foundTriage(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.incomplete, key)
}
