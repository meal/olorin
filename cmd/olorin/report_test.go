package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/report"
	"github.com/meal/olorin/internal/testenv"
)

// wantReport renders the report of a stored Incident the way the command is
// to: the validated brief, then the Markdown of it; without an
// investigation, the report of what the Incident itself says.
func wantReport(t *testing.T, c client.Client, ns, name string) string {
	t.Helper()
	var inc v1alpha1.Incident
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &inc); err != nil {
		t.Fatal(err)
	}
	if inc.Status.Investigation == nil {
		out, err := report.Markdown(&inc, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	k, err := investigate.LoadKnowledge(knowledgeDir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := investigate.Brief(&inc, k)
	if err != nil {
		t.Fatal(err)
	}
	out, err := report.Markdown(&inc, &b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReportCommand(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	storedIncident(t, c, ns, "inc-done", true)
	storedIncident(t, c, ns, "inc-new", false)
	kc := kubeconfig(t, restCfg)
	t.Setenv("POD_NAMESPACE", "")
	t.Setenv("OLORIN_KNOWLEDGE", "")

	done, fresh := wantReport(t, c, ns, "inc-done"), wantReport(t, c, ns, "inc-new")
	for _, want := range []string{"# Incident report: OldestMessageAgeHigh", "## Measurements", "| E1 |", "## Root cause", "## Follow-ups"} {
		if !strings.Contains(done, want) {
			t.Fatalf("test setup: the report of an investigated incident lacks %q:\n%s", want, done)
		}
	}
	if !strings.Contains(fresh, "No investigation is stored") || strings.Contains(fresh, "## Measurements") {
		t.Fatalf("test setup: the report without an investigation:\n%s", fresh)
	}

	args := func(extra ...string) []string {
		return append([]string{"report"}, append(extra, "--kubeconfig", kc)...)
	}
	tests := []struct {
		name   string
		args   []string
		env    map[string]string
		code   int
		stdout string // exact; "" → must be empty
		stderr string
	}{
		{name: "prints the report", args: args("inc-done", "--namespace", ns, "--knowledge", knowledgeDir), stdout: done},
		{name: "flags may come first", args: args("--namespace", ns, "--knowledge", knowledgeDir, "inc-done"), stdout: done},
		{name: "defaults come from the environment", args: args("inc-done"), stdout: done,
			env: map[string]string{"POD_NAMESPACE": ns, "OLORIN_KNOWLEDGE": knowledgeDir}},
		{name: "without an investigation, what is known", args: args("inc-new", "--namespace", ns, "--knowledge", knowledgeDir), stdout: fresh},
		{name: "unknown incident", args: args("inc-nope", "--namespace", ns, "--knowledge", knowledgeDir), code: 1,
			stderr: `olorin: incident "inc-nope" not found in namespace "` + ns + `"` + "\n"},
		{name: "missing argument", args: args("--namespace", ns, "--knowledge", knowledgeDir), code: 2, stderr: "an incident name is required\nusage: olorin"},
		{name: "extra argument", args: args("inc-done", "inc-new", "--namespace", ns, "--knowledge", knowledgeDir), code: 2, stderr: `unexpected argument "inc-new"`},
		{name: "unknown flag", args: args("inc-done", "--nope"), code: 2, stderr: "flag provided but not defined"},
		{name: "missing knowledge directory", args: args("inc-done", "--namespace", ns, "--knowledge", "/nonexistent/knowledge"), code: 1, stderr: "/nonexistent/knowledge"},
		{name: "knowledge not set", args: args("inc-done", "--namespace", ns), code: 1, stderr: "--knowledge"},
		{name: "namespace not set", args: args("inc-done", "--knowledge", knowledgeDir), code: 1, stderr: "namespace unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			var stdout, stderr bytes.Buffer
			if code := run(tt.args, &stdout, &stderr); code != tt.code {
				t.Fatalf("exit code = %d, want %d; stdout: %s; stderr: %s", code, tt.code, stdout.String(), stderr.String())
			}
			if stdout.String() != tt.stdout {
				t.Errorf("stdout:\n%s\nwant:\n%s", stdout.String(), tt.stdout)
			}
			if !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stderr %q does not contain %q", stderr.String(), tt.stderr)
			}
			if tt.code == 0 && stderr.Len() != 0 {
				t.Errorf("a printed report came with stderr: %q", stderr.String())
			}
		})
	}
}

// A record the brief rejects yields an error and no partial report.
func TestReportCommandPrintsNothingForATamperedRecord(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	storedIncident(t, c, ns, "inc-tampered", true)
	var inc v1alpha1.Incident
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "inc-tampered"}, &inc); err != nil {
		t.Fatal(err)
	}
	inc.Status.Investigation.Evidence[0].Value = "lots"
	if err := c.Status().Update(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"report", "inc-tampered", "--namespace", ns, "--knowledge", knowledgeDir, "--kubeconfig", kubeconfig(t, restCfg)}, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "lots") {
		t.Errorf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

// Hostile alert text reaches the report only escaped: the command prints
// what report.Markdown made of it and adds nothing of its own.
func TestReportCommandEscapesOutsideText(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	storedIncidentWith(t, c, ns, "inc-hostile", false, func(spec *v1alpha1.IncidentSpec) {
		spec.AlertName = "<script>alert(1)</script> # Root cause | [x](http://evil.example)"
	})
	var stdout, stderr bytes.Buffer
	code := run([]string{"report", "inc-hostile", "--namespace", ns, "--knowledge", knowledgeDir, "--kubeconfig", kubeconfig(t, restCfg)}, &stdout, &stderr)
	if code != 0 || stdout.String() != wantReport(t, c, ns, "inc-hostile") {
		t.Fatalf("code = %d, stderr = %q, stdout:\n%s", code, stderr.String(), stdout.String())
	}
	for _, raw := range []string{"<script>", "](http://evil.example)"} {
		if strings.Contains(stdout.String(), raw) {
			t.Errorf("the report holds %q unescaped:\n%s", raw, stdout.String())
		}
	}
}
