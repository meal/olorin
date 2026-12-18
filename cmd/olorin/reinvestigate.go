package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/investigate"
)

// now is the clock of the commands; a test sets it.
var now = time.Now

// requestToken is the value `olorin reinvestigate` sets the annotation to:
// "r" and the time in Unix seconds. The controller only compares it with
// the request the stored investigation answered.
func requestToken(at time.Time) string { return "r" + strconv.FormatInt(at.Unix(), 10) }

// runReinvestigate asks the operator to investigate a firing Incident again
// by setting the annotation olorin.io/reinvestigate to a new value, and
// prints what will happen. It changes nothing else: the patch holds the one
// annotation, and the investigation controller does the rest.
//
// It refuses, saying why, where the controller would ignore the request: an
// Incident that is not firing or is superseded, one that has had its
// investigations, one that has none yet (the first is still to come and
// would only record the value), and a value the stored investigation has
// already answered.
func runReinvestigate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reinvestigate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		namespace  = fs.String("namespace", os.Getenv("POD_NAMESPACE"), "namespace of the Incident")
		kubeconfig = fs.String("kubeconfig", "", "client configuration file")
	)
	name, code := incidentName(fs, args, stderr)
	if code != 0 {
		return code
	}
	out, err := reinvestigate(context.Background(), name, *namespace, *kubeconfig)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	_, _ = io.WriteString(stdout, out)
	return 0
}

func reinvestigate(ctx context.Context, name, namespace, kubeconfig string) (string, error) {
	if namespace == "" {
		return "", errors.New("namespace unknown: set --namespace or POD_NAMESPACE")
	}
	c, err := incidentClient(kubeconfig)
	if err != nil {
		return "", err
	}
	var inc v1alpha1.Incident
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &inc); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("incident %q not found in namespace %q", name, namespace)
		}
		return "", fmt.Errorf("read incident %q: %w", name, err)
	}
	token := requestToken(now())
	inv := inc.Status.Investigation
	run := investigate.RunOf(inv)
	switch {
	case inc.Spec.State != v1alpha1.StateFiring:
		return "", fmt.Errorf("incident %s is not firing (%s); only a firing incident is investigated again", name, inc.Spec.State)
	case meta.IsStatusConditionTrue(inc.Status.Conditions, v1alpha1.ConditionSuperseded) || inc.Status.Phase == v1alpha1.PhaseSuperseded:
		return "", fmt.Errorf("incident %s is superseded by a newer episode; only the newest is investigated again", name)
	case inv == nil:
		return "", fmt.Errorf("incident %s has no investigation yet; there is nothing to repeat", name)
	case run >= v1alpha1.MaxInvestigationRuns:
		return "", fmt.Errorf("incident %s has had its %d investigations; no more are run for this episode", name, v1alpha1.MaxInvestigationRuns)
	case inv.Request == token:
		return "", fmt.Errorf("incident %s was investigated for request %s this very second; ask again in a moment", name, token)
	}

	// A merge patch of the one annotation: no other annotation, no label and
	// nothing of spec or status is sent, so nothing else can be overwritten.
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]string{v1alpha1.AnnotationReinvestigate: token}},
	})
	if err != nil {
		return "", err
	}
	if err := c.Patch(ctx, &inc, client.RawPatch(types.MergePatchType, patch)); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("incident %q not found in namespace %q", name, namespace)
		}
		return "", fmt.Errorf("annotate incident %q: %w", name, err)
	}
	var w strings.Builder
	fmt.Fprintf(&w, "incident %s: investigation %d of at most %d requested (%s=%s)\n",
		name, run+1, v1alpha1.MaxInvestigationRuns, v1alpha1.AnnotationReinvestigate, token)
	w.WriteString("The operator reads the evidence again and replaces the stored investigation as a whole, " +
		"with its triage and its model assessment. Nothing happens if the incident resolves first.\n")
	fmt.Fprintf(&w, "`olorin brief %s` prints the new investigation once it is stored.\n", name)
	return w.String(), nil
}
