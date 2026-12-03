package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"no command", nil, 2, "usage: olorin controller"},
		{"unknown command", []string{"frobnicate"}, 2, "usage: olorin controller"},
		{"unknown flag", []string{"controller", "--nope"}, 2, "flag provided but not defined"},
		{"stray argument", []string{"controller", "extra"}, 2, `unexpected argument "extra"`},
		{"missing config flag", []string{"controller"}, 1, "--config is required"},
		{"bad config names the field", []string{"controller", "--config", filepath.Join("..", "..", "internal", "config", "testdata", "bad-retention.yaml")}, 1, "retention"},
		{"missing namespace", []string{"controller", "--config", filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml")}, 1, "namespace unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POD_NAMESPACE", "")
			var out bytes.Buffer
			if code := run(tt.args, &out); code != tt.code {
				t.Errorf("exit code = %d, want %d; output: %s", code, tt.code, out.String())
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("output %q does not contain %q", out.String(), tt.want)
			}
		})
	}
}
