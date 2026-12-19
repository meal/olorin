package config

import (
	"path/filepath"
	"strconv"
	"testing"
)

// caFileRule is what every refused CA file path is told.
const caFileRule = " must be the absolute path of a file, without ., .. or empty elements and without a trailing slash"

func TestCheckCAFile(t *testing.T) {
	for _, p := range []string{
		"",
		"/etc/olorin/ca/ca.crt",
		"/ca.crt",
		"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/olorin/ca/..data",    // dots inside a name are a name
		"/etc/olorin/ca/my ca.pem", // so is a space
	} {
		if err := CheckCAFile("--ca-file", p); err != nil {
			t.Errorf("CheckCAFile(%q) = %v, want it accepted", p, err)
		}
	}
	for _, p := range []string{
		"ca.crt",
		"ca/ca.crt",
		"./ca.crt",
		"../ca.crt",
		"~/ca.crt",
		"$HOME/ca.crt",
		" ",
		" /etc/olorin/ca/ca.crt",
		"file:///etc/olorin/ca/ca.crt",
		`C:\olorin\ca.crt`,
		"/etc/olorin/ca/../ca.crt",
		"/etc/olorin/ca/../../passwd",
		"/etc/olorin/./ca.crt",
		"/etc/olorin/ca/.",
		"/etc/olorin/ca/..",
		"/..",
		"/etc//ca.crt",
		"//etc/olorin/ca/ca.crt",
		"/etc/olorin/ca/",
		"/etc/olorin/ca//",
		"/",
	} {
		err := CheckCAFile("--ca-file", p)
		if want := "--ca-file: " + strconv.Quote(p) + caFileRule; err == nil || err.Error() != want {
			t.Errorf("CheckCAFile(%q) = %v, want the error %q", p, err, want)
		}
	}
}

// TestLoadCAFile: the path is stored as written and the file is not opened
// by the load: it is read when the first connection is made.
func TestLoadCAFile(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent", "ca.crt")
	const sa = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"

	cfg, err := Load(onto(t, "no-evidence.yaml",
		"evidence:\n  prometheus:\n    url: https://prometheus.monitoring:9090\n    caFile: "+absent+"\n"+advisorOK+"  caFile: "+sa+"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Prometheus == nil || cfg.Prometheus.CAFile != absent || cfg.Prometheus.TokenFile != "" {
		t.Errorf("Prometheus = %+v, want caFile %s and no token file", cfg.Prometheus, absent)
	}
	if cfg.Advisor == nil || cfg.Advisor.CAFile != sa || cfg.Advisor.TokenFile != "" || cfg.Advisor.Agent != nil {
		t.Errorf("Advisor = %+v, want caFile %s, no token file and no agent", cfg.Advisor, sa)
	}

	// A CA file beside an http address is not an error: it is not used.
	cfg, err = Load(onto(t, "no-evidence.yaml",
		"evidence:\n  prometheus:\n    url: http://prometheus.monitoring:9090\n    caFile: /etc/olorin/ca/ca.crt\n"))
	if err != nil || cfg.Prometheus == nil || cfg.Prometheus.CAFile != "/etc/olorin/ca/ca.crt" {
		t.Errorf("Load = %+v, %v; want the CA file kept beside an http address", cfg, err)
	}

	// Without a value the key is as if absent.
	cfg, err = Load(onto(t, "no-evidence.yaml",
		"evidence:\n  prometheus:\n    url: https://prometheus.monitoring:9090\n    caFile:\n"+advisorOK+"  caFile: ''\n"))
	if err != nil || cfg.Prometheus.CAFile != "" || cfg.Advisor.CAFile != "" {
		t.Errorf("Load = %+v, %v; want no CA file", cfg, err)
	}
}

func TestLoadCAFileRejects(t *testing.T) {
	const prometheus = "evidence:\n  prometheus:\n    url: https://prometheus.monitoring:9090\n"
	tests := []struct{ name, block, want string }{
		{"prometheus: relative", prometheus + "    caFile: ca.crt\n", `evidence.prometheus.caFile: "ca.crt"` + caFileRule},
		{"prometheus: parent element", prometheus + "    caFile: /etc/olorin/ca/../tokens/prometheus\n", `evidence.prometheus.caFile: "/etc/olorin/ca/../tokens/prometheus"` + caFileRule},
		{"prometheus: the directory", prometheus + "    caFile: /etc/olorin/ca/\n", `evidence.prometheus.caFile: "/etc/olorin/ca/"` + caFileRule},
		{"prometheus: the address is checked first", "evidence:\n  prometheus:\n    url: prometheus.monitoring:9090\n    caFile: ca.crt\n", `evidence.prometheus.url: "prometheus.monitoring:9090" must start with http:// or https://`},
		{"advisor: relative", advisorOK + "  caFile: ca/model.crt\n", `advisor.caFile: "ca/model.crt"` + caFileRule},
		{"advisor: current element", advisorOK + "  caFile: /etc/olorin/./ca.crt\n", `advisor.caFile: "/etc/olorin/./ca.crt"` + caFileRule},
		{"advisor: doubled slash", advisorOK + "  caFile: /etc/olorin//ca.crt\n", `advisor.caFile: "/etc/olorin//ca.crt"` + caFileRule},
		{"advisor: the root", advisorOK + "  caFile: /\n", `advisor.caFile: "/"` + caFileRule},
		{"advisor: a number", advisorOK + "  caFile: 5\n", `advisor.caFile: "5"` + caFileRule},
		{"advisor: checked with a disabled agent", advisorOK + "  caFile: ca.crt\n  agent:\n    enabled: false\n", `advisor.caFile: "ca.crt"` + caFileRule},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rejected(t, onto(t, "no-evidence.yaml", tt.block), tt.want)
		})
	}
}
