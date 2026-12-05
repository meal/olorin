package evidence

import (
	"strings"
	"testing"
)

func TestCleanLabel(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"worker-2", "worker-2", true},
		{"a.b:c/d_e-f", "a.b:c/d_e-f", true},
		{"reporting 19, worker", "reporting_19__worker", true},
		{"a=b;(c)[d]é", "a_b__c__d__", true},
		{"\n", "_", false},
		{"", "", false},
		{" é ", "___", false},
		{strings.Repeat("a", 80), strings.Repeat("a", 63), true},
	} {
		if got, ok := CleanLabel(tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("CleanLabel(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestValidLabel(t *testing.T) {
	for s, want := range map[string]bool{
		"worker-2": true, "_": true, strings.Repeat("a", 63): true,
		"": false, strings.Repeat("a", 64): false, "a b": false, "a,b": false, "a\nb": false, "é": false, "a=b": false,
	} {
		if got := ValidLabel(s); got != want {
			t.Errorf("ValidLabel(%q) = %v, want %v", s, got, want)
		}
	}
}
