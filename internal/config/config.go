// Package config loads the operator's configuration file: how long to keep
// finished incidents, how many may be open, and which webhook sources exist.
package config

import (
	"fmt"
	"time"

	"github.com/meal/olorin/internal/yamlfile"
	"k8s.io/apimachinery/pkg/util/validation"
)

// maxStoredLabels bounds how many alert label keys a source may store.
const maxStoredLabels = 16

// Config is the validated operator configuration.
type Config struct {
	Retention        time.Duration
	MaxOpenIncidents int
	Sources          []Source
}

// Source is one webhook sender. Cluster and Environment are the identity every
// incident from it carries; they never come from the alert.
type Source struct {
	Name         string   `yaml:"name"`
	Type         string   `yaml:"type"`
	TokenFile    string   `yaml:"tokenFile"`
	Cluster      string   `yaml:"cluster"`
	Environment  string   `yaml:"environment"`
	ServiceLabel string   `yaml:"serviceLabel"`
	Services     []string `yaml:"services"`
	StoredLabels []string `yaml:"storedLabels"`
}

// file is the on-disk shape; retention is a string so a bad value is reported
// by field name.
type file struct {
	Retention        string   `yaml:"retention"`
	MaxOpenIncidents int      `yaml:"maxOpenIncidents"`
	Sources          []Source `yaml:"sources"`
}

// Load reads and validates the configuration at path. Every error names the
// file and, for invalid values, the field.
func Load(path string) (*Config, error) {
	var f file
	if err := yamlfile.Load(path, &f); err != nil {
		return nil, err
	}
	cfg, err := f.validate()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func (f *file) validate() (*Config, error) {
	retention, err := time.ParseDuration(f.Retention)
	if err != nil {
		return nil, fmt.Errorf("retention: %q is not a duration such as 168h", f.Retention)
	}
	if retention <= 0 {
		return nil, fmt.Errorf("retention: must be greater than zero, got %q", f.Retention)
	}
	if f.MaxOpenIncidents < 1 {
		return nil, fmt.Errorf("maxOpenIncidents: must be at least 1, got %d", f.MaxOpenIncidents)
	}
	if len(f.Sources) == 0 {
		return nil, fmt.Errorf("sources: at least one source is required")
	}
	seen := map[string]bool{}
	for i := range f.Sources {
		s := &f.Sources[i]
		if err := s.validate(i); err != nil {
			return nil, err
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("sources[%d].name: duplicate source name %q", i, s.Name)
		}
		seen[s.Name] = true
	}
	return &Config{Retention: retention, MaxOpenIncidents: f.MaxOpenIncidents, Sources: f.Sources}, nil
}

func (s *Source) validate(i int) error {
	if errs := validation.IsDNS1123Label(s.Name); len(errs) > 0 {
		return fmt.Errorf("sources[%d].name: %q is not a DNS label: %s", i, s.Name, errs[0])
	}
	if s.Type != "grafana" {
		return fmt.Errorf("sources[%d].type: %q is not supported, must be grafana", i, s.Type)
	}
	for _, req := range []struct{ field, value string }{
		{"tokenFile", s.TokenFile},
		{"cluster", s.Cluster},
		{"environment", s.Environment},
		{"serviceLabel", s.ServiceLabel},
	} {
		if req.value == "" {
			return fmt.Errorf("sources[%d].%s: must not be empty", i, req.field)
		}
	}
	if len(s.Services) == 0 {
		return fmt.Errorf("sources[%d].services: at least one service is required", i)
	}
	if len(s.StoredLabels) > maxStoredLabels {
		return fmt.Errorf("sources[%d].storedLabels: %d entries, at most %d allowed", i, len(s.StoredLabels), maxStoredLabels)
	}
	return nil
}

// Source returns the configured source with the given name.
func (c *Config) Source(name string) (*Source, bool) {
	for i := range c.Sources {
		if c.Sources[i].Name == name {
			return &c.Sources[i], true
		}
	}
	return nil, false
}

// AllowsService reports whether the source accepts alerts for service.
func (s *Source) AllowsService(service string) bool {
	for _, allowed := range s.Services {
		if allowed == service {
			return true
		}
	}
	return false
}
