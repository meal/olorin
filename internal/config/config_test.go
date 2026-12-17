package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadValid(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "valid.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Retention != 168*time.Hour {
		t.Errorf("Retention = %v, want 168h", cfg.Retention)
	}
	if cfg.MaxOpenIncidents != 500 {
		t.Errorf("MaxOpenIncidents = %d, want 500", cfg.MaxOpenIncidents)
	}
	src, ok := cfg.Source("grafana-staging")
	if !ok {
		t.Fatal("source grafana-staging not found")
	}
	if src.Cluster != "demo" || src.Environment != "staging" || src.ServiceLabel != "service" ||
		src.Type != "grafana" || src.TokenFile != "/etc/olorin/tokens/grafana-staging" {
		t.Errorf("source fields wrong: %+v", src)
	}
	if len(src.StoredLabels) != 3 {
		t.Errorf("StoredLabels = %v", src.StoredLabels)
	}
	if !src.AllowsService("demo-worker") {
		t.Error("demo-worker should be allowed")
	}
	if src.AllowsService("other") {
		t.Error("other should not be allowed")
	}
	if _, ok := cfg.Source("nope"); ok {
		t.Error("unknown source found")
	}

	worker, ok := src.Service("demo-worker")
	if !ok {
		t.Fatal("Service(demo-worker) not found")
	}
	if worker != (Service{Name: "demo-worker", Namespace: "staging-demo", Deployment: "demo-worker"}) {
		t.Errorf("demo-worker = %+v, want deployment defaulted to the name", worker)
	}
	api, ok := src.Service("demo-api")
	if !ok || api.Deployment != "api" || api.Namespace != "staging-demo" {
		t.Errorf("demo-api = %+v, %v", api, ok)
	}
	if _, ok := src.Service("other"); ok {
		t.Error("Service(other) found")
	}

	if cfg.Prometheus == nil {
		t.Fatal("Prometheus is nil")
	}
	if cfg.Prometheus.URL != "http://prometheus.monitoring:9090" ||
		cfg.Prometheus.TokenFile != "/etc/olorin/tokens/prometheus" {
		t.Errorf("Prometheus = %+v", cfg.Prometheus)
	}
}

func TestLoadNoEvidence(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "no-evidence.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Prometheus != nil {
		t.Errorf("Prometheus = %+v, want nil", cfg.Prometheus)
	}
}

func TestLoadRejects(t *testing.T) {
	tests := []struct {
		file string
		want string
	}{
		{"unknown-field.yaml", "bogus"},
		{"no-sources.yaml", "sources"},
		{"duplicate-name.yaml", "duplicate"},
		{"bad-name.yaml", "sources[0].name"},
		{"bad-type.yaml", "sources[0].type"},
		{"empty-token-file.yaml", "sources[0].tokenFile"},
		{"empty-services.yaml", "sources[0].services"},
		{"zero-retention.yaml", "retention"},
		{"bad-retention.yaml", "retention"},
		{"zero-max-open.yaml", "maxOpenIncidents"},
		{"too-many-labels.yaml", "sources[0].storedLabels"},
		{"old-services-strings.yaml", "sources[0].services"},
		{"service-no-namespace.yaml", "sources[0].services[0].namespace"},
		{"bad-namespace-upper.yaml", "sources[0].services[0].namespace"},
		{"bad-namespace-quote.yaml", "sources[0].services[0].namespace"},
		{"bad-namespace-space.yaml", "sources[0].services[0].namespace"},
		{"bad-namespace-brace.yaml", "sources[0].services[0].namespace"},
		{"bad-deployment-upper.yaml", "sources[0].services[0].deployment"},
		{"bad-deployment-quote.yaml", "sources[0].services[0].deployment"},
		{"bad-deployment-space.yaml", "sources[0].services[0].deployment"},
		{"bad-deployment-brace.yaml", "sources[0].services[0].deployment"},
		{"bad-service-name-quote.yaml", "sources[0].services[0].name"},
		{"bad-service-name-space.yaml", "sources[0].services[0].name"},
		{"bad-service-name-braces.yaml", "sources[0].services[0].name"},
		{"bad-service-name-empty.yaml", "sources[0].services[0].name"},
		{"duplicate-service.yaml", "sources[0].services[1].name"},
		{"bad-prometheus-url-no-scheme.yaml", "evidence.prometheus.url"},
		{"bad-prometheus-url-ftp.yaml", "evidence.prometheus.url"},
		{"bad-prometheus-url-no-host.yaml", "evidence.prometheus.url"},
		{"bad-prometheus-url-userinfo.yaml", "evidence.prometheus.url"},
		{"bad-prometheus-url-query.yaml", "evidence.prometheus.url"},
		{"bad-prometheus-ca-relative.yaml", "evidence.prometheus.caFile"},
		{"bad-prometheus-ca-dotdot.yaml", "evidence.prometheus.caFile"},
		{"bad-prometheus-ca-directory.yaml", "evidence.prometheus.caFile"},
		{"bad-prometheus-unknown-key.yaml", "caBundle"},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			path := filepath.Join("testdata", tt.file)
			cfg, err := Load(path)
			if err == nil {
				t.Fatalf("Load succeeded: %+v", cfg)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not contain %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), tt.file) {
				t.Errorf("error %q does not name the file", err)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join("testdata", "absent.yaml")); err == nil {
		t.Fatal("Load succeeded on a missing file")
	}
}

// withAdvisor writes valid.yaml with the given advisor block appended and
// returns the file's path.
func withAdvisor(t *testing.T, block string) string {
	t.Helper()
	base, err := os.ReadFile(filepath.Join("testdata", "valid.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "advisor.yaml")
	if err := os.WriteFile(path, append(base, []byte(block)...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadAdvisor(t *testing.T) {
	cfg, err := Load(withAdvisor(t, `
advisor:
  url: http://model.example.invalid:11434/v1
  model: some-model
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Advisor{URL: "http://model.example.invalid:11434/v1", Model: "some-model", Budget: 90 * time.Second}
	if cfg.Advisor == nil || *cfg.Advisor != want {
		t.Errorf("Advisor = %+v, want %+v (defaults: budget 90s, no reasoning)", cfg.Advisor, want)
	}

	cfg, err = Load(withAdvisor(t, `
advisor:
  url: https://model.example.invalid/v1
  model: some-model
  tokenFile: /etc/olorin/tokens/advisor
  budget: 2m
  reasoning:
    reads: low
    hypotheses: medium
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want = Advisor{URL: "https://model.example.invalid/v1", Model: "some-model", TokenFile: "/etc/olorin/tokens/advisor", Budget: 2 * time.Minute}
	want.Reasoning.Reads, want.Reasoning.Hypotheses = "low", "medium"
	if cfg.Advisor == nil || *cfg.Advisor != want {
		t.Errorf("Advisor = %+v, want %+v", cfg.Advisor, want)
	}
}

func TestLoadNoAdvisor(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "valid.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Advisor != nil {
		t.Errorf("Advisor = %+v, want nil without an advisor block", cfg.Advisor)
	}
}

func TestLoadAdvisorRejects(t *testing.T) {
	const ok = "  url: http://model.example.invalid/v1\n  model: m\n"
	tests := []struct {
		name, block, want string
	}{
		{"url without scheme", "  url: model.example.invalid/v1\n  model: m\n", "advisor.url"},
		{"ftp url", "  url: ftp://model.example.invalid/v1\n  model: m\n", "advisor.url"},
		{"url without host", "  url: http:///v1\n  model: m\n", "advisor.url"},
		{"url with user info", "  url: http://u:p@model.example.invalid/v1\n  model: m\n", "advisor.url"},
		{"url with query", "  url: \"http://model.example.invalid/v1?x=1\"\n  model: m\n", "advisor.url"},
		{"url with fragment", "  url: \"http://model.example.invalid/v1#x\"\n  model: m\n", "advisor.url"},
		{"no url", "  model: m\n", "advisor.url"},
		{"empty model", "  url: http://model.example.invalid/v1\n", "advisor.model"},
		{"budget too short", ok + "  budget: 5s\n", "advisor.budget"},
		{"budget too long", ok + "  budget: 301s\n", "advisor.budget"},
		{"budget not a duration", ok + "  budget: abc\n", "advisor.budget"},
		{"reasoning reads with a digit", ok + "  reasoning:\n    reads: low1\n", "advisor.reasoning.reads"},
		{"reasoning reads upper case", ok + "  reasoning:\n    reads: Low\n", "advisor.reasoning.reads"},
		{"reasoning hypotheses with a space", ok + "  reasoning:\n    hypotheses: \"very high\"\n", "advisor.reasoning.hypotheses"},
		{"unknown field", ok + "  temperature: 1\n", "temperature"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withAdvisor(t, "\nadvisor:\n"+tt.block)
			cfg, err := Load(path)
			if err == nil {
				t.Fatalf("Load succeeded: %+v", cfg.Advisor)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestLoadAdvisorBudgetBounds(t *testing.T) {
	for _, b := range []string{"10s", "300s"} {
		cfg, err := Load(withAdvisor(t, "\nadvisor:\n  url: http://model.example.invalid/v1\n  model: m\n  budget: "+b+"\n"))
		if err != nil {
			t.Errorf("budget %s: %v, want accepted", b, err)
			continue
		}
		if want, _ := time.ParseDuration(b); cfg.Advisor.Budget != want {
			t.Errorf("budget %s: got %v", b, cfg.Advisor.Budget)
		}
	}
}

func TestCheckURLAndReasoning(t *testing.T) {
	if err := CheckURL("--url", "http://model.example.invalid/v1"); err != nil {
		t.Errorf("CheckURL on a good URL: %v", err)
	}
	for _, raw := range []string{"", "model:1", "ftp://h", "http:///v1", "http://u:p@h", "http://h/?x=1", "http://h/?", "http://h/#x"} {
		if err := CheckURL("--url", raw); err == nil || !strings.HasPrefix(err.Error(), "--url: ") {
			t.Errorf("CheckURL(%q) = %v, want an error starting with the field", raw, err)
		}
	}
	for _, v := range []string{"", "low", "medium"} {
		if err := CheckReasoning("--reasoning-reads", v); err != nil {
			t.Errorf("CheckReasoning(%q) = %v", v, err)
		}
	}
	for _, v := range []string{"Low", "low1", "very high", "-"} {
		if err := CheckReasoning("--reasoning-reads", v); err == nil || !strings.HasPrefix(err.Error(), "--reasoning-reads: ") {
			t.Errorf("CheckReasoning(%q) = %v, want an error starting with the field", v, err)
		}
	}
}

// withBlock writes valid.yaml with block appended and returns the file's path.
func withBlock(t *testing.T, block string) string {
	t.Helper()
	return withAdvisor(t, block)
}

func TestSlackBlock(t *testing.T) {
	t.Run("full block loads as given", func(t *testing.T) {
		cfg, err := Load(withBlock(t, `
slack:
  channel: C0123456789
  tokenFile: /etc/olorin/slack/token
  apiURL: http://127.0.0.1:8080/api
`))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		want := Slack{Channel: "C0123456789", TokenFile: "/etc/olorin/slack/token", APIURL: "http://127.0.0.1:8080/api"}
		if cfg.Slack == nil || *cfg.Slack != want {
			t.Errorf("Slack = %+v, want %+v", cfg.Slack, want)
		}
	})
	t.Run("absent apiURL becomes the default", func(t *testing.T) {
		cfg, err := Load(withBlock(t, "\nslack:\n  channel: G0123456789\n  tokenFile: /etc/olorin/slack/token\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Slack == nil || cfg.Slack.APIURL != DefaultSlackAPIURL || DefaultSlackAPIURL != "https://slack.com/api" {
			t.Errorf("Slack = %+v, want apiURL %s", cfg.Slack, DefaultSlackAPIURL)
		}
	})
	t.Run("absent block is nil", func(t *testing.T) {
		cfg, err := Load(filepath.Join("testdata", "valid.yaml"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Slack != nil {
			t.Errorf("Slack = %+v, want nil", cfg.Slack)
		}
	})
	t.Run("the token file is not opened", func(t *testing.T) {
		if _, err := Load(withBlock(t, "\nslack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/missing\n")); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
}

func TestSlackBlockRejects(t *testing.T) {
	const tok = "  tokenFile: /etc/olorin/slack/token\n"
	const ch = "  channel: C0123456789\n"
	tests := []struct {
		name, block, want string
	}{
		{"name instead of ID", "slack:\n  channel: general\n" + tok, "slack.channel"},
		{"hash name", "slack:\n  channel: '#general'\n" + tok, "slack.channel"},
		{"too short", "slack:\n  channel: C123\n" + tok, "slack.channel"},
		{"empty channel", "slack:\n  channel: ''\n" + tok, "slack.channel"},
		{"no channel", "slack:\n" + tok, "slack.channel"},
		{"empty token file", "slack:\n" + ch + "  tokenFile: ''\n", "slack.tokenFile"},
		{"no token file", "slack:\n" + ch, "slack.tokenFile"},
		{"other token directory", "slack:\n" + ch + "  tokenFile: /etc/olorin/tokens/slack\n", "slack.tokenFile"},
		{"escaping the directory", "slack:\n" + ch + "  tokenFile: /etc/olorin/slack/../tokens/x\n", "slack.tokenFile"},
		{"relative path", "slack:\n" + ch + "  tokenFile: slack/token\n", "slack.tokenFile"},
		{"the directory itself", "slack:\n" + ch + "  tokenFile: /etc/olorin/slack/\n", "slack.tokenFile"},
		{"ftp url", "slack:\n" + ch + tok + "  apiURL: ftp://x\n", "slack.apiURL"},
		{"user info", "slack:\n" + ch + tok + "  apiURL: https://u:p@x\n", "slack.apiURL"},
		{"query", "slack:\n" + ch + tok + "  apiURL: https://x/api?a=b\n", "slack.apiURL"},
	}
	// An invalid slack block does not fail the load: the operator runs as
	// without one, and the error is kept for the Slack process to refuse.
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := withBlock(t, "\n"+tc.block)
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load error = %v, want the load to succeed", err)
			}
			if cfg.Slack != nil {
				t.Errorf("Slack = %+v, want nil", cfg.Slack)
			}
			if cfg.SlackErr == nil || !strings.Contains(cfg.SlackErr.Error(), tc.want) || !strings.HasPrefix(cfg.SlackErr.Error(), path+": ") {
				t.Errorf("SlackErr = %v, want one naming %s and the file", cfg.SlackErr, tc.want)
			}
			if len(cfg.Sources) == 0 {
				t.Error("the rest of the configuration was not loaded")
			}
		})
	}
}

// TestSlackBlockShapeErrors: an unknown key inside the slack block, or a
// slack value that is not a mapping, is kept as SlackErr like an invalid
// value: nothing inside the block stops the operator.
func TestSlackBlockShapeErrors(t *testing.T) {
	for name, tc := range map[string]struct{ block, want string }{
		"unknown key in the block": {"slack:\n  chanel: C0123456789\n  tokenFile: /etc/olorin/slack/token\n", "chanel"},
		"block not a mapping":      {"slack: true\n", "slack"},
		"block a list":             {"slack:\n  - C0123456789\n", "slack"},
		"channel twice":            {"slack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/token\n  channel: C9999999999\n", "slack.channel"},
		"tokenFile twice":          {"slack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/token\n  tokenFile: /etc/olorin/slack/other\n", "slack.tokenFile"},
	} {
		t.Run(name, func(t *testing.T) {
			path := withBlock(t, "\n"+tc.block)
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load error = %v, want the load to succeed", err)
			}
			if cfg.Slack != nil {
				t.Errorf("Slack = %+v, want nil", cfg.Slack)
			}
			if cfg.SlackErr == nil || !strings.Contains(cfg.SlackErr.Error(), tc.want) || !strings.HasPrefix(cfg.SlackErr.Error(), path+": slack") {
				t.Errorf("SlackErr = %v, want one naming %q, the file and the block", cfg.SlackErr, tc.want)
			}
			if len(cfg.Sources) == 0 {
				t.Error("the rest of the configuration was not loaded")
			}
		})
	}
}

// TestSlackBlockDuplicateKey: the error names both lines of the key.
func TestSlackBlockDuplicateKey(t *testing.T) {
	cfg, err := Load(withBlock(t, "\nslack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/token\n  channel: C9999999999\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SlackErr == nil || !strings.Contains(cfg.SlackErr.Error(), "slack.channel: lines 23 and 25: key given twice") {
		t.Errorf("SlackErr = %v, want slack.channel with lines 23 and 25", cfg.SlackErr)
	}
}

// TestSlackBlockEmpty: "slack:" with no value is no block, as before.
func TestSlackBlockEmpty(t *testing.T) {
	cfg, err := Load(withBlock(t, "\nslack:\n"))
	if err != nil || cfg.Slack != nil || cfg.SlackErr != nil {
		t.Errorf("Load = %+v, %v; want no block and no error", cfg, err)
	}
}

// TestFileErrorsStayFatal: outside the slack block the file is as strict as
// before: an unknown top-level key, an unknown key in another block, and a
// YAML error fail the load.
func TestFileErrorsStayFatal(t *testing.T) {
	for name, block := range map[string]string{
		"unknown top-level key":       "slak:\n  channel: C0123456789\n",
		"unknown key in advisor":      "advisor:\n  url: http://model.example.invalid/v1\n  model: m\n  modle: m\n",
		"YAML syntax inside slack":    "slack:\n  channel: [C0123456789\n",
		"slack twice":                 "slack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/token\nslack:\n  channel: C9999999999\n  tokenFile: /etc/olorin/slack/token\n",
		"advisor key twice":           "advisor:\n  url: http://model.example.invalid/v1\n  model: m\n  model: n\n",
		"valid slack, unknown at top": "slack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/token\nextra: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(withBlock(t, "\n"+block)); err == nil {
				t.Error("Load succeeded")
			}
		})
	}
}

func TestSlackBlockValidHasNoError(t *testing.T) {
	cfg, err := Load(withBlock(t, "\nslack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/token\n"))
	if err != nil || cfg.SlackErr != nil || cfg.Slack == nil {
		t.Errorf("Load = %+v, %v; want the block and no SlackErr", cfg, err)
	}
}

func TestLoadAlertmanagerSource(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "alertmanager.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	src, ok := cfg.Source("alertmanager-staging")
	if !ok || src.Type != TypeAlertmanager {
		t.Fatalf("source = %+v, found %v", src, ok)
	}
}

func TestBadTypeNamesTheSupportedOnes(t *testing.T) {
	_, err := Load(filepath.Join("testdata", "bad-type.yaml"))
	if err == nil {
		t.Fatal("Load accepted type nagios")
	}
	for _, want := range []string{`"nagios"`, TypeGrafana, TypeAlertmanager} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}
