// Package hack_test tests the scripts in hack/ that have no cluster behind them.
package hack_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// releaseVersion runs hack/release-version.sh against a chart with the given
// version and appVersion and returns its stdout, stderr and exit status.
func releaseVersion(t *testing.T, tag, chartVersion, appVersion string) (string, string, int) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not on PATH")
	}
	dir := t.TempDir()
	chart := "apiVersion: v2\nname: olorin\nversion: " + chartVersion + "\nappVersion: \"" + appVersion + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte(chart), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "release-version.sh", tag, dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	status := 0
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		status = exit.ExitCode()
	}
	return strings.TrimSpace(stdout.String()), stderr.String(), status
}

func TestReleaseVersionAccepts(t *testing.T) {
	for _, tc := range []struct {
		name, tag, chartVersion, appVersion, want string
	}{
		{"a final tag that agrees with the chart", "v0.1.0", "0.1.0", "0.1.0", "0.1.0"},
		{"a later final tag", "v1.12.3", "1.12.3", "1.12.3", "1.12.3"},
		{"a pre-release of the chart's version", "v0.1.0-rc.1", "0.1.0", "0.1.0", "0.1.0-rc.1"},
		{"a pre-release ahead of the chart", "v0.2.0-rc.1", "0.1.0", "0.1.0", "0.2.0-rc.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, stderr, status := releaseVersion(t, tc.tag, tc.chartVersion, tc.appVersion)
			if status != 0 {
				t.Fatalf("exit status %d: %s", status, stderr)
			}
			if got != tc.want {
				t.Errorf("version = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReleaseVersionRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, tag, chartVersion, appVersion, reason string
	}{
		{"a final tag ahead of the chart version", "v0.2.0", "0.1.0", "0.2.0", "has version '0.1.0'"},
		{"a final tag ahead of the appVersion", "v0.2.0", "0.2.0", "0.1.0", "has appVersion '0.1.0'"},
		{"a tag without the v", "0.1.0", "0.1.0", "0.1.0", "is not v<major>"},
		{"a tag with two numbers", "v0.1", "0.1.0", "0.1.0", "is not v<major>"},
		{"a tag with a leading zero", "v0.01.0", "0.1.0", "0.1.0", "is not v<major>"},
		{"a tag with an empty pre-release", "v0.1.0-", "0.1.0", "0.1.0", "is not v<major>"},
		{"a tag with build metadata", "v0.1.0+build", "0.1.0", "0.1.0", "is not v<major>"},
		{"a tag with shell text", "v0.1.0;id", "0.1.0", "0.1.0", "is not v<major>"},
		{"no tag", "", "0.1.0", "0.1.0", "usage:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, stderr, status := releaseVersion(t, tc.tag, tc.chartVersion, tc.appVersion)
			if status != 2 {
				t.Fatalf("exit status %d, want 2 (stdout %q, stderr %q)", status, got, stderr)
			}
			if got != "" {
				t.Errorf("printed %q for a refused tag", got)
			}
			if !strings.Contains(stderr, tc.reason) {
				t.Errorf("stderr %q does not give the reason %q", stderr, tc.reason)
			}
		})
	}
}

// The chart in this repository must be releasable under its own version.
func TestTheChartAgreesWithItsOwnTag(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not on PATH")
	}
	chart := filepath.Join("..", "charts", "olorin")
	b, err := os.ReadFile(filepath.Join(chart, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var version string
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "version:"); ok {
			version = strings.TrimSpace(v)
		}
	}
	if version == "" {
		t.Fatal("Chart.yaml has no version")
	}
	out, err := exec.Command("bash", "release-version.sh", "v"+version, chart).CombinedOutput()
	if err != nil {
		t.Fatalf("v%s is refused: %v\n%s", version, err, out)
	}
}

// The README's install commands and the landing page name a version; both
// must name the one the chart carries, or a version bump leaves them behind.
func TestTheDocsNameTheChartVersion(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "charts", "olorin", "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var version string
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "version:"); ok {
			version = strings.TrimSpace(v)
		}
	}
	if version == "" {
		t.Fatal("Chart.yaml has no version")
	}

	readme, err := os.ReadFile(filepath.Join("..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	const ref = "oci://ghcr.io/meal/charts/olorin --version "
	rest, found := string(readme), 0
	for {
		_, after, ok := strings.Cut(rest, ref)
		if !ok {
			break
		}
		found++
		got := strings.TrimRight(strings.Fields(after)[0], "`")
		if got != version {
			t.Errorf("README.md installs chart version %s, the chart is %s", got, version)
		}
		rest = after
	}
	if found == 0 {
		t.Errorf("README.md never names %q", ref)
	}

	page, err := os.ReadFile(filepath.Join("..", "site", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "release is " + version + "."; !strings.Contains(string(page), want) {
		t.Errorf("site/index.html does not say %q", want)
	}
}
