package main

import (
	"bytes"
	"strings"
	"testing"
)

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Chdir("../..")
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRunAllPrintsBothHeaders(t *testing.T) {
	code, stdout, stderr := runCLI(t)
	if code != 0 || stderr != "" {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
	a := strings.Index(stdout, "=== db-saturation ===")
	b := strings.Index(stdout, "=== worker-capacity ===")
	if a < 0 || b < 0 || a > b {
		t.Errorf("headers missing or out of order:\n%s", stdout)
	}
}

func TestSingleScenario(t *testing.T) {
	code, stdout, _ := runCLI(t, "db-saturation")
	if code != 0 || !strings.Contains(stdout, "=== db-saturation ===") || strings.Contains(stdout, "=== worker-capacity ===") {
		t.Errorf("code %d:\n%s", code, stdout)
	}
}

func TestUnknownScenarioExitsNonZero(t *testing.T) {
	code, stdout, stderr := runCLI(t, "nope")
	if code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr, "worker-capacity") || !strings.Contains(stderr, "db-saturation") {
		t.Errorf("stderr %q does not list the available scenarios", stderr)
	}
	if stdout != "" {
		t.Errorf("stdout %q, want nothing", stdout)
	}
}

func TestFailureInSecondScenarioPrintsNoPartialOutput(t *testing.T) {
	code, stdout, _ := runCLI(t, "db-saturation", "nope")
	if code != 1 || stdout != "" {
		t.Errorf("code %d, stdout %q", code, stdout)
	}
}

func TestCustomDirsFlag(t *testing.T) {
	code, _, stderr := runCLI(t, "-incidents", "does/not/exist")
	if code != 1 || !strings.Contains(stderr, "does/not/exist") {
		t.Errorf("code %d, stderr %q", code, stderr)
	}
}
