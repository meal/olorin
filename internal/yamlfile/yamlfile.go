// Package yamlfile loads YAML files strictly: unknown fields are errors and
// every error names the file it came from.
package yamlfile

import (
	"fmt"
	"os"

	"go.yaml.in/yaml/v4"
)

// Load decodes the YAML file at path into out.
func Load(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Load(data, out, yaml.WithKnownFields()); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}
