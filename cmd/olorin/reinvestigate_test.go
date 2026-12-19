package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/testenv"
)

// clockAt makes the command's clock stand still for one test.
func clockAt(t *testing.T, at time.Time) {
	t.Helper()
	old := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = old })
}

func getIncidentT(t *testing.T, c client.Client, ns, name string) *v1alpha1.Incident {
	t.Helper()
	var inc v1alpha1.Incident
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &inc); err != nil {
		t.Fatal(err)
	}
	return &inc
}

func TestReinvestigateCommand(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	kc := kubeconfig(t, restCfg)
	t.Setenv("POD_NAMESPACE", "")
	t.Setenv("OLORIN_KNOWLEDGE", "")
	ctx := context.Background()
	asked := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	clockAt(t, asked)
	const token = "r1797505200" // asked, in Unix seconds
	if got := "r" + time.Unix(1797505200, 0).UTC().Format(time.RFC3339); got != "r2026-12-17T11:00:00Z" {
		t.Fatalf("test setup: the token does not name the clock's time: %s", got)
	}

	storedIncident(t, c, ns, "inc-first", true)
	storedIncident(t, c, ns, "inc-new", false)

	// A third run answered an earlier request; a request is already waiting.
	storedIncident(t, c, ns, "inc-third", true)
	third := getIncidentT(t, c, ns, "inc-third")
	third.Annotations = map[string]string{v1alpha1.AnnotationReinvestigate: "by-hand", "team": "payments"}
	if err := c.Update(ctx, third); err != nil {
		t.Fatal(err)
	}
	third.Status.Investigation.Run, third.Status.Investigation.Request = 3, "r1797500000"
	if err := c.Status().Update(ctx, third); err != nil {
		t.Fatal(err)
	}

	storedIncident(t, c, ns, "inc-spent", true)
	spent := getIncidentT(t, c, ns, "inc-spent")
	spent.Status.Investigation.Run, spent.Status.Investigation.Request = v1alpha1.MaxInvestigationRuns, "r1797500000"
	if err := c.Status().Update(ctx, spent); err != nil {
		t.Fatal(err)
	}

	storedIncident(t, c, ns, "inc-resolved", true)
	resolved := getIncidentT(t, c, ns, "inc-resolved")
	resolved.Spec.State = v1alpha1.StateResolved
	if err := c.Update(ctx, resolved); err != nil {
		t.Fatal(err)
	}

	storedIncident(t, c, ns, "inc-superseded", true)
	superseded := getIncidentT(t, c, ns, "inc-superseded")
	meta.SetStatusCondition(&superseded.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionTrue, Reason: "NewerEpisode", Message: "a newer episode exists",
	})
	if err := c.Status().Update(ctx, superseded); err != nil {
		t.Fatal(err)
	}

	// The same second as the request the stored investigation answered.
	storedIncident(t, c, ns, "inc-same", true)
	same := getIncidentT(t, c, ns, "inc-same")
	same.Status.Investigation.Run, same.Status.Investigation.Request = 2, token
	if err := c.Status().Update(ctx, same); err != nil {
		t.Fatal(err)
	}

	args := func(extra ...string) []string {
		return append([]string{"reinvestigate"}, append(extra, "--kubeconfig", kc)...)
	}
	tests := []struct {
		name     string
		incident string // read before and after; "" → none
		args     []string
		env      map[string]string
		code     int
		stdout   []string // each must be in stdout; none → stdout must be empty
		stderr   string
		set      bool // the annotation must now be token
	}{
		{name: "asks for a second investigation", incident: "inc-first", args: args("inc-first", "--namespace", ns), set: true,
			stdout: []string{"incident inc-first: investigation 2 of at most 5 requested", v1alpha1.AnnotationReinvestigate + "=" + token, "olorin brief inc-first"}},
		{name: "replaces a waiting request and keeps other annotations", incident: "inc-third", args: args("--namespace", ns, "inc-third"), set: true,
			stdout: []string{"incident inc-third: investigation 4 of at most 5 requested"}},
		{name: "the namespace comes from the environment", incident: "inc-first", args: args("inc-first"), set: true,
			env: map[string]string{"POD_NAMESPACE": ns}, stdout: []string{"investigation 2 of at most 5"}},
		{name: "refuses when the runs are used up", incident: "inc-spent", args: args("inc-spent", "--namespace", ns), code: 1,
			stderr: "olorin: incident inc-spent has had its 5 investigations; no more are run for this episode\n"},
		{name: "refuses a resolved incident", incident: "inc-resolved", args: args("inc-resolved", "--namespace", ns), code: 1,
			stderr: "olorin: incident inc-resolved is not firing (resolved); only a firing incident is investigated again\n"},
		{name: "refuses a superseded incident", incident: "inc-superseded", args: args("inc-superseded", "--namespace", ns), code: 1,
			stderr: "olorin: incident inc-superseded is superseded by a newer episode; only the newest is investigated again\n"},
		{name: "refuses an incident not investigated yet", incident: "inc-new", args: args("inc-new", "--namespace", ns), code: 1,
			stderr: "olorin: incident inc-new has no investigation yet; there is nothing to repeat\n"},
		{name: "refuses a request the investigation already answered", incident: "inc-same", args: args("inc-same", "--namespace", ns), code: 1,
			stderr: "olorin: incident inc-same was investigated for request " + token + " this very second; ask again in a moment\n"},
		{name: "unknown incident", args: args("inc-nope", "--namespace", ns), code: 1,
			stderr: `olorin: incident "inc-nope" not found in namespace "` + ns + `"` + "\n"},
		{name: "namespace not set", args: args("inc-first"), code: 1, stderr: "namespace unknown"},
		{name: "missing argument", args: args("--namespace", ns), code: 2, stderr: "an incident name is required\nusage: olorin"},
		{name: "extra argument", args: args("inc-first", "inc-third", "--namespace", ns), code: 2, stderr: `unexpected argument "inc-third"`},
		{name: "unknown flag", args: args("inc-first", "--knowledge", knowledgeDir), code: 2, stderr: "flag provided but not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			var before *v1alpha1.Incident
			if tt.incident != "" {
				before = getIncidentT(t, c, ns, tt.incident)
			}
			var stdout, stderr bytes.Buffer
			if code := run(tt.args, &stdout, &stderr); code != tt.code {
				t.Fatalf("exit code = %d, want %d; stdout: %s; stderr: %s", code, tt.code, stdout.String(), stderr.String())
			}
			for _, want := range tt.stdout {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout %q does not contain %q", stdout.String(), want)
				}
			}
			if len(tt.stdout) == 0 && stdout.Len() != 0 {
				t.Errorf("a refused request printed to stdout: %q", stdout.String())
			}
			if tt.code == 0 && stderr.Len() != 0 {
				t.Errorf("stderr = %q", stderr.String())
			}
			if tt.code != 0 && !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stderr %q does not contain %q", stderr.String(), tt.stderr)
			}
			if tt.code == 1 && strings.Count(stderr.String(), "\n") != 1 {
				t.Errorf("a refusal is one line, got %q", stderr.String())
			}
			if before == nil {
				return
			}
			after := getIncidentT(t, c, ns, tt.incident)
			// Metadata only: the alert and everything the controllers wrote
			// are exactly what they were.
			if !equality.Semantic.DeepEqual(before.Spec, after.Spec) || !equality.Semantic.DeepEqual(before.Status, after.Status) {
				t.Errorf("spec or status changed:\nbefore %+v\nafter  %+v", before, after)
			}
			if !equality.Semantic.DeepEqual(before.Labels, after.Labels) {
				t.Errorf("labels changed: %v, were %v", after.Labels, before.Labels)
			}
			if !tt.set {
				if !equality.Semantic.DeepEqual(before.Annotations, after.Annotations) {
					t.Errorf("a refused request changed the annotations: %v, were %v", after.Annotations, before.Annotations)
				}
				return
			}
			if got := after.Annotations[v1alpha1.AnnotationReinvestigate]; got != token {
				t.Errorf("%s = %q, want %q", v1alpha1.AnnotationReinvestigate, got, token)
			}
			for k, v := range before.Annotations {
				if k != v1alpha1.AnnotationReinvestigate && after.Annotations[k] != v {
					t.Errorf("annotation %s = %q, was %q", k, after.Annotations[k], v)
				}
			}
		})
	}
}

// The token is what the controller honours: printable ASCII without spaces,
// within the length limit, and new every second.
func TestReinvestigateToken(t *testing.T) {
	a := requestToken(time.Unix(1797505200, 999_000_000))
	b := requestToken(time.Unix(1797505201, 0))
	if a != "r1797505200" || b != "r1797505201" {
		t.Errorf("tokens %q and %q", a, b)
	}
	if len(a) > v1alpha1.MaxRequestLength {
		t.Errorf("token %q is longer than %d", a, v1alpha1.MaxRequestLength)
	}
}
