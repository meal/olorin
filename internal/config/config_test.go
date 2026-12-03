package config

import (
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
