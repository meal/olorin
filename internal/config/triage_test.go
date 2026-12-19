package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// onto writes the fixture base with block appended and returns the file's
// path. valid.yaml has an evidence block and no advisor, triage or slack
// block; no-evidence.yaml has none of them.
func onto(t *testing.T, base, block string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", base))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, append(data, []byte(block)...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// advisorOK is an advisor block that loads; the agent blocks of the tests
// are appended to it.
const advisorOK = "advisor:\n  url: http://model.example.invalid/v1\n  model: m\n"

// triageLogsOn is a triage block with log excerpts switched on.
const triageLogsOn = "triage:\n  enabled: true\n  logs:\n    enabled: true\n"

// rejected fails the test unless loading path fails with exactly want after
// the file's name.
func rejected(t *testing.T, path, want string) {
	t.Helper()
	cfg, err := Load(path)
	if err == nil {
		t.Fatalf("Load succeeded: triage %+v, advisor %+v, prometheus %+v", cfg.Triage, cfg.Advisor, cfg.Prometheus)
	}
	if got := err.Error(); got != path+": "+want {
		t.Errorf("error %q, want %q after the file's name", got, want)
	}
}

// TestLimitsAreTheDocumentedOnes pins the numbers the design and the chart's
// values state.
func TestLimitsAreTheDocumentedOnes(t *testing.T) {
	if DefaultLogTailLines != 200 || MinLogTailLines != 10 || MaxLogTailLines != 1000 {
		t.Errorf("triage.logs.tailLines: default %d in %d to %d, want 200 in 10 to 1000", DefaultLogTailLines, MinLogTailLines, MaxLogTailLines)
	}
	if DefaultAgentRounds != 3 || MaxAgentRounds != 6 {
		t.Errorf("advisor.agent.maxRounds: default %d, at most %d; want 3, at most 6", DefaultAgentRounds, MaxAgentRounds)
	}
	if DefaultAgentReads != 6 || MaxAgentReads != 12 {
		t.Errorf("advisor.agent.maxReads: default %d, at most %d; want 6, at most 12", DefaultAgentReads, MaxAgentReads)
	}
}

// TestLoadTriageAgent loads a file with every new block switched on and
// every value given.
func TestLoadTriageAgent(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "triage-agent.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := (&Triage{Logs: &TriageLogs{TailLines: 500}}); !reflect.DeepEqual(cfg.Triage, want) {
		t.Errorf("Triage = %+v (logs %+v), want logs with 500 lines", cfg.Triage, cfg.Triage.Logs)
	}
	if want := (Prometheus{URL: "https://prometheus.monitoring:9090", TokenFile: "/etc/olorin/tokens/prometheus", CAFile: "/etc/olorin/ca/ca.crt"}); cfg.Prometheus == nil || *cfg.Prometheus != want {
		t.Errorf("Prometheus = %+v, want %+v", cfg.Prometheus, want)
	}
	want := &Advisor{
		URL: "https://model.example.invalid/v1", Model: "some-model", Budget: DefaultAdvisorBudget,
		CAFile: "/etc/olorin/ca/model.crt",
		Agent:  &Agent{MaxRounds: 4, MaxReads: 8, Logs: true, Reasoning: "low"},
	}
	if !reflect.DeepEqual(cfg.Advisor, want) {
		t.Errorf("Advisor = %+v (agent %+v), want %+v (agent %+v)", cfg.Advisor, cfg.Advisor.Agent, want, want.Agent)
	}
	if cfg.Slack != nil || cfg.SlackErr != nil || cfg.Retention != 168*time.Hour || len(cfg.Sources) != 1 {
		t.Errorf("the rest of the file was not loaded as before: %+v", cfg)
	}
}

// TestLoadTriageAgentDefaults loads a file that only switches the blocks on.
func TestLoadTriageAgentDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "triage-agent-defaults.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := (&Triage{Logs: &TriageLogs{TailLines: 200}}); !reflect.DeepEqual(cfg.Triage, want) {
		t.Errorf("Triage = %+v, want logs with the default 200 lines", cfg.Triage)
	}
	if cfg.Advisor == nil || cfg.Advisor.Agent == nil {
		t.Fatalf("Advisor = %+v, want an agent", cfg.Advisor)
	}
	if want := (Agent{MaxRounds: 3, MaxReads: 6}); *cfg.Advisor.Agent != want {
		t.Errorf("Agent = %+v, want %+v (the defaults; logs off, no reasoning)", *cfg.Advisor.Agent, want)
	}
	if cfg.Advisor.CAFile != "" || cfg.Prometheus != nil {
		t.Errorf("CAFile %q, Prometheus %+v; want neither", cfg.Advisor.CAFile, cfg.Prometheus)
	}
}

// TestLoadWithoutTheNewBlocks: a file written for the release before has
// no triage and no agent, and its advisor and Prometheus name no CA file.
func TestLoadWithoutTheNewBlocks(t *testing.T) {
	cfg, err := Load(onto(t, "valid.yaml", advisorOK+"  budget: 2m\n  reasoning:\n    reads: low\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Triage != nil {
		t.Errorf("Triage = %+v, want nil", cfg.Triage)
	}
	if cfg.Advisor == nil || cfg.Advisor.Agent != nil || cfg.Advisor.CAFile != "" {
		t.Errorf("Advisor = %+v, want one without agent and CA file", cfg.Advisor)
	}
	if cfg.Prometheus == nil || cfg.Prometheus.CAFile != "" {
		t.Errorf("Prometheus = %+v, want one without CA file", cfg.Prometheus)
	}
}

func TestTriage(t *testing.T) {
	logs := func(n int) *Triage { return &Triage{Logs: &TriageLogs{TailLines: n}} }
	tests := []struct {
		name, block string
		want        *Triage
	}{
		{"no block", "", nil},
		{"block without a value", "triage:\n", nil},
		{"empty block", "triage: {}\n", nil},
		{"disabled", "triage:\n  enabled: false\n", nil},
		{"enabled", "triage:\n  enabled: true\n", &Triage{}},
		{"enabled, logs without a value", "triage:\n  enabled: true\n  logs:\n", &Triage{}},
		{"enabled, logs empty", "triage:\n  enabled: true\n  logs: {}\n", &Triage{}},
		{"enabled, logs disabled", "triage:\n  enabled: true\n  logs:\n    enabled: false\n", &Triage{}},
		{"enabled, logs disabled with a tail", "triage:\n  enabled: true\n  logs:\n    enabled: false\n    tailLines: 50\n", &Triage{}},
		{"enabled, only a tail", "triage:\n  enabled: true\n  logs:\n    tailLines: 50\n", &Triage{}},
		{"logs enabled: the default tail", triageLogsOn, logs(200)},
		{"logs enabled: tail without a value", triageLogsOn + "    tailLines:\n", logs(200)},
		{"logs enabled: the smallest tail", triageLogsOn + "    tailLines: 10\n", logs(10)},
		{"logs enabled: the largest tail", triageLogsOn + "    tailLines: 1000\n", logs(1000)},
		{"logs enabled: a tail between", triageLogsOn + "    tailLines: 37\n", logs(37)},
		{"logs before enabled in the file", "triage:\n  logs:\n    enabled: true\n  enabled: true\n", logs(200)},
		{"disabled with valid logs values", "triage:\n  enabled: false\n  logs:\n    enabled: false\n    tailLines: 1000\n", nil},
		{"only a logs tail", "triage:\n  logs:\n    tailLines: 10\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(onto(t, "valid.yaml", tt.block))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if !reflect.DeepEqual(cfg.Triage, tt.want) {
				t.Errorf("Triage = %+v, want %+v", cfg.Triage, tt.want)
			}
		})
	}
}

// TestTriageRejects: every limit with its message. The values of a block
// that is switched off are checked like those of one that is on.
func TestTriageRejects(t *testing.T) {
	const outside = " is outside 10 to 1000"
	tests := []struct{ name, block, want string }{
		{"tail below the minimum", triageLogsOn + "    tailLines: 9\n", "triage.logs.tailLines: 9" + outside},
		{"tail above the maximum", triageLogsOn + "    tailLines: 1001\n", "triage.logs.tailLines: 1001" + outside},
		{"a tail of zero is not the default", triageLogsOn + "    tailLines: 0\n", "triage.logs.tailLines: 0" + outside},
		{"negative tail", triageLogsOn + "    tailLines: -200\n", "triage.logs.tailLines: -200" + outside},
		{"tail checked with logs disabled", "triage:\n  enabled: true\n  logs:\n    enabled: false\n    tailLines: 5\n", "triage.logs.tailLines: 5" + outside},
		{"tail checked with triage disabled", "triage:\n  enabled: false\n  logs:\n    enabled: false\n    tailLines: 5000\n", "triage.logs.tailLines: 5000" + outside},
		{"tail checked without any switch", "triage:\n  logs:\n    tailLines: 0\n", "triage.logs.tailLines: 0" + outside},
		{"logs without triage", "triage:\n  logs:\n    enabled: true\n", "triage.logs.enabled: needs triage.enabled"},
		{"logs with triage disabled", "triage:\n  enabled: false\n  logs:\n    enabled: true\n    tailLines: 100\n", "triage.logs.enabled: needs triage.enabled"},
		{"a bad tail is named before the missing switch", "triage:\n  logs:\n    enabled: true\n    tailLines: 1\n", "triage.logs.tailLines: 1" + outside},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rejected(t, onto(t, "valid.yaml", tt.block), tt.want)
		})
	}
}

func TestAgent(t *testing.T) {
	const on = advisorOK + "  agent:\n    enabled: true\n"
	tests := []struct {
		name, block string
		want        *Agent
	}{
		{"no agent", advisorOK, nil},
		{"agent without a value", advisorOK + "  agent:\n", nil},
		{"empty agent", advisorOK + "  agent: {}\n", nil},
		{"disabled", advisorOK + "  agent:\n    enabled: false\n", nil},
		{"enabled: the defaults", on, &Agent{MaxRounds: 3, MaxReads: 6}},
		{"counts without a value", on + "    maxRounds:\n    maxReads:\n", &Agent{MaxRounds: 3, MaxReads: 6}},
		{"the smallest counts", on + "    maxRounds: 1\n    maxReads: 1\n", &Agent{MaxRounds: 1, MaxReads: 1}},
		{"the largest counts", on + "    maxRounds: 6\n    maxReads: 12\n", &Agent{MaxRounds: 6, MaxReads: 12}},
		{"only the rounds", on + "    maxRounds: 2\n", &Agent{MaxRounds: 2, MaxReads: 6}},
		{"only the reads", on + "    maxReads: 9\n", &Agent{MaxRounds: 3, MaxReads: 9}},
		{"more rounds than reads", on + "    maxRounds: 6\n    maxReads: 1\n", &Agent{MaxRounds: 6, MaxReads: 1}},
		{"reasoning", on + "    reasoning: low\n", &Agent{MaxRounds: 3, MaxReads: 6, Reasoning: "low"}},
		{"logs off", on + "    logs: false\n", &Agent{MaxRounds: 3, MaxReads: 6}},
		{"logs with triage.logs", triageLogsOn + on + "    logs: true\n", &Agent{MaxRounds: 3, MaxReads: 6, Logs: true}},
		{"logs with triage.logs later in the file", on + "    logs: true\n" + triageLogsOn, &Agent{MaxRounds: 3, MaxReads: 6, Logs: true}},
		{"no logs although triage has them", triageLogsOn + on, &Agent{MaxRounds: 3, MaxReads: 6}},
		{"disabled with valid values", advisorOK + "  agent:\n    enabled: false\n    maxRounds: 6\n    maxReads: 12\n    reasoning: high\n", nil},
		// Nothing of a disabled agent is used, so its logs switch asks for
		// nothing of triage.
		{"disabled, logs without triage.logs", advisorOK + "  agent:\n    enabled: false\n    logs: true\n", nil},
		{"only values, logs without triage.logs", advisorOK + "  agent:\n    logs: true\n    maxReads: 4\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(onto(t, "valid.yaml", tt.block))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Advisor == nil {
				t.Fatal("Advisor is nil")
			}
			if !reflect.DeepEqual(cfg.Advisor.Agent, tt.want) {
				t.Errorf("Agent = %+v, want %+v", cfg.Advisor.Agent, tt.want)
			}
			if cfg.Advisor.URL != "http://model.example.invalid/v1" || cfg.Advisor.Model != "m" || cfg.Advisor.Budget != DefaultAdvisorBudget ||
				cfg.Advisor.Reasoning.Reads != "" || cfg.Advisor.Reasoning.Hypotheses != "" {
				t.Errorf("Advisor = %+v, want the rest of the block as without an agent", cfg.Advisor)
			}
		})
	}
}

// TestAgentRejects: every limit with its message; a disabled agent's values
// are checked too.
func TestAgentRejects(t *testing.T) {
	const (
		on        = advisorOK + "  agent:\n    enabled: true\n"
		off       = advisorOK + "  agent:\n    enabled: false\n"
		rounds    = " is outside 1 to 6"
		reads     = " is outside 1 to 12"
		reasoning = " must be lower-case letters only, such as low or medium"
		needsLogs = "advisor.agent.logs: needs triage.logs.enabled: there are no log excerpts to show without it"
	)
	tests := []struct{ name, block, want string }{
		{"no rounds", on + "    maxRounds: 0\n", "advisor.agent.maxRounds: 0" + rounds},
		{"too many rounds", on + "    maxRounds: 7\n", "advisor.agent.maxRounds: 7" + rounds},
		{"negative rounds", on + "    maxRounds: -1\n", "advisor.agent.maxRounds: -1" + rounds},
		{"no reads", on + "    maxReads: 0\n", "advisor.agent.maxReads: 0" + reads},
		{"too many reads", on + "    maxReads: 13\n", "advisor.agent.maxReads: 13" + reads},
		{"negative reads", on + "    maxReads: -6\n", "advisor.agent.maxReads: -6" + reads},
		{"rounds are named before reads", on + "    maxReads: 0\n    maxRounds: 0\n", "advisor.agent.maxRounds: 0" + rounds},
		{"reasoning in upper case", on + "    reasoning: Low\n", `advisor.agent.reasoning: "Low"` + reasoning},
		{"reasoning with a space", on + "    reasoning: very high\n", `advisor.agent.reasoning: "very high"` + reasoning},
		{"reasoning with a digit", on + "    reasoning: low1\n", `advisor.agent.reasoning: "low1"` + reasoning},
		{"rounds checked when disabled", off + "    maxRounds: 0\n", "advisor.agent.maxRounds: 0" + rounds},
		{"reads checked when disabled", off + "    maxReads: 99\n", "advisor.agent.maxReads: 99" + reads},
		{"reasoning checked when disabled", off + "    reasoning: LOW\n", `advisor.agent.reasoning: "LOW"` + reasoning},
		{"reads checked without a switch", advisorOK + "  agent:\n    maxReads: 13\n", "advisor.agent.maxReads: 13" + reads},
		{"logs without triage", on + "    logs: true\n", needsLogs},
		{"logs with triage but no triage.logs", "triage:\n  enabled: true\n" + on + "    logs: true\n", needsLogs},
		{"logs with triage.logs disabled", "triage:\n  enabled: true\n  logs:\n    enabled: false\n    tailLines: 100\n" + on + "    logs: true\n", needsLogs},
		{"logs with triage disabled", "triage:\n  enabled: false\n" + on + "    logs: true\n", needsLogs},
		{"logs with triage later in the file, without logs", on + "    logs: true\n" + "triage:\n  enabled: true\n", needsLogs},
		{"an agent needs the advisor's address", "advisor:\n  model: m\n  agent:\n    enabled: true\n", `advisor.url: "" must start with http:// or https://`},
		{"triage is checked before the advisor", on + "    maxRounds: 0\n" + triageLogsOn + "    tailLines: 1\n", "triage.logs.tailLines: 1 is outside 10 to 1000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rejected(t, onto(t, "valid.yaml", tt.block), tt.want)
		})
	}
}
