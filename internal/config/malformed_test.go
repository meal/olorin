package config

import (
	"strings"
	"testing"
)

// The files below are refused by the YAML decoder, before any value is
// checked: a key a block does not have, a key given twice, a value of the
// wrong kind. The message is the decoder's; what is pinned is that the load
// fails, names the file and the key, and names a block by a type name
// rather than by a Go struct literal.

// malformed fails the test unless loading path fails in the decoder with an
// error that names the file and key.
func malformed(t *testing.T, path, key string) {
	t.Helper()
	cfg, err := Load(path)
	if err == nil {
		t.Fatalf("Load succeeded: triage %+v, advisor %+v, prometheus %+v", cfg.Triage, cfg.Advisor, cfg.Prometheus)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "parse "+path+": ") || !strings.Contains(msg, key) {
		t.Errorf("error %q, want a parse error naming the file and %q", msg, key)
	}
	if strings.Contains(msg, "struct {") {
		t.Errorf("error %q shows a Go struct literal", msg)
	}
}

// TestTriageMalformed: a key the triage block does not have, at any level,
// and a value of the wrong kind stop the load.
func TestTriageMalformed(t *testing.T) {
	tests := []struct{ name, block, key string }{
		{"unknown key in triage", "triage:\n  enabeld: true\n", "enabeld"},
		{"unknown key beside known ones", "triage:\n  enabled: true\n  events: true\n", "events"},
		{"unknown key in logs", triageLogsOn + "    lines: 100\n", "lines"},
		{"another case of a key", triageLogsOn + "    taillines: 100\n", "taillines"},
		{"tailLines one level up", "triage:\n  enabled: true\n  tailLines: 100\n", "tailLines"},
		{"logs at the top level", "logs:\n  enabled: true\n", "logs"},
		{"triage not a mapping", "triage: true\n", "triageFile"},
		{"triage a list", "triage:\n  - enabled: true\n", "triageFile"},
		{"logs not a mapping", "triage:\n  enabled: true\n  logs: true\n", "triageLogsFile"},
		{"enabled not a boolean", "triage:\n  enabled: 1\n", "bool"},
		{"enabled a quoted word", "triage:\n  enabled: \"true\"\n", "bool"},
		{"logs.enabled not a boolean", "triage:\n  enabled: true\n  logs:\n    enabled: all\n", "bool"},
		{"tailLines not a number", triageLogsOn + "    tailLines: many\n", "int"},
		{"tailLines a quoted number", triageLogsOn + "    tailLines: \"100\"\n", "int"},
		{"tailLines a fraction", triageLogsOn + "    tailLines: 99.5\n", "int"},
		{"tailLines too large for an integer", triageLogsOn + "    tailLines: 99999999999999999999\n", "int"},
		{"triage twice", "triage:\n  enabled: true\ntriage:\n  enabled: true\n", `"triage" already defined`},
		{"enabled twice", "triage:\n  enabled: true\n  enabled: false\n", `"enabled" already defined`},
		{"logs twice", triageLogsOn + "  logs:\n    enabled: false\n", `"logs" already defined`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			malformed(t, onto(t, "valid.yaml", tt.block), tt.key)
		})
	}
}

// TestAgentMalformed: the same for the advisor.agent block.
func TestAgentMalformed(t *testing.T) {
	const on = advisorOK + "  agent:\n    enabled: true\n"
	tests := []struct{ name, block, key string }{
		{"unknown key in agent", on + "    rounds: 3\n", "rounds"},
		{"another case of a key", on + "    maxrounds: 3\n", "maxrounds"},
		{"a key of triage.logs", on + "    tailLines: 100\n", "tailLines"},
		{"agent keys one level up", advisorOK + "  maxRounds: 3\n", "maxRounds"},
		{"agent at the top level", advisorOK + "agent:\n  enabled: true\n", "agent"},
		{"the agent's reasoning beside the two steps'", advisorOK + "  reasoning:\n    agent: low\n", "agent"},
		{"agent not a mapping", advisorOK + "  agent: true\n", "agentFile"},
		{"agent a list", advisorOK + "  agent:\n    - enabled: true\n", "agentFile"},
		{"enabled not a boolean", advisorOK + "  agent:\n    enabled: 1\n", "bool"},
		{"logs not a boolean", on + "    logs: all\n", "bool"},
		{"maxRounds not a number", on + "    maxRounds: three\n", "int"},
		{"maxRounds a quoted number", on + "    maxRounds: \"3\"\n", "int"},
		{"maxReads a fraction", on + "    maxReads: 2.5\n", "int"},
		{"maxReads too large for an integer", on + "    maxReads: 99999999999999999999\n", "int"},
		{"reasoning a mapping", on + "    reasoning:\n      agent: low\n", "string"},
		{"agent twice", on + "  agent:\n    enabled: true\n", `"agent" already defined`},
		{"maxRounds twice", on + "    maxRounds: 2\n    maxRounds: 3\n", `"maxRounds" already defined`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			malformed(t, onto(t, "valid.yaml", tt.block), tt.key)
		})
	}
}

// TestCAFileMalformed: the same for the two caFile keys.
func TestCAFileMalformed(t *testing.T) {
	const prometheus = "evidence:\n  prometheus:\n    url: https://prometheus.monitoring:9090\n"
	tests := []struct{ name, block, key string }{
		{"prometheus: unknown key", prometheus + "    caBundle: /etc/olorin/ca/ca.crt\n", "caBundle"},
		{"prometheus: another case of the key", prometheus + "    cafile: /etc/olorin/ca/ca.crt\n", "cafile"},
		{"prometheus: a list", prometheus + "    caFile: [/etc/olorin/ca/ca.crt]\n", "string"},
		{"prometheus: the key twice", prometheus + "    caFile: /a.crt\n    caFile: /b.crt\n", `"caFile" already defined`},
		{"evidence: the key one level up", "evidence:\n  caFile: /etc/olorin/ca/ca.crt\n", "caFile"},
		{"advisor: unknown key", advisorOK + "  caBundle: /etc/olorin/ca/ca.crt\n", "caBundle"},
		{"advisor: another case of the key", advisorOK + "  CAFile: /etc/olorin/ca/ca.crt\n", "CAFile"},
		{"advisor: a mapping", advisorOK + "  caFile:\n    path: /etc/olorin/ca/ca.crt\n", "string"},
		{"advisor: the key twice", advisorOK + "  caFile: /a.crt\n  caFile: /b.crt\n", `"caFile" already defined`},
		{"at the top level", "caFile: /etc/olorin/ca/ca.crt\n", "caFile"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			malformed(t, onto(t, "no-evidence.yaml", tt.block), tt.key)
		})
	}
}
