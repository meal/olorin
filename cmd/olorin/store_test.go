package main

import (
	"flag"
	"io"
	"slices"
	"testing"
)

func TestPositional(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		words     []string
		refused   bool
		namespace string
		verbose   bool
	}{
		{name: "nothing"},
		{name: "words only", args: []string{"a", "b"}, words: []string{"a", "b"}},
		{name: "flags before, between and after the words",
			args:  []string{"-v", "a", "--namespace", "x", "b", "--v=false"},
			words: []string{"a", "b"}, namespace: "x"},
		{name: "a flag with its value in one argument", args: []string{"a", "-namespace=x", "b"},
			words: []string{"a", "b"}, namespace: "x"},
		{name: "a boolean flag takes no value from the next argument", args: []string{"-v", "true"},
			words: []string{"true"}, verbose: true},
		{name: "a lone - is a word", args: []string{"a", "-", "b"}, words: []string{"a", "-", "b"}},
		{name: "after -- everything is a word", args: []string{"a", "-v", "--", "-x", "--namespace", "y", "--", "-h"},
			words: []string{"a", "-x", "--namespace", "y", "--", "-h"}, verbose: true},
		{name: "-- first", args: []string{"--", "-a", "b"}, words: []string{"-a", "b"}},
		{name: "-- after the first words", args: []string{"a", "b", "--", "-c"}, words: []string{"a", "b", "-c"}},
		{name: "-- last", args: []string{"a", "--"}, words: []string{"a"}},
		{name: "-- as the value of a flag ends nothing", args: []string{"--namespace", "--", "-v", "a"},
			words: []string{"a"}, namespace: "--", verbose: true},
		{name: "a value that looks like a flag is a value", args: []string{"--namespace", "-v", "a"},
			words: []string{"a"}, namespace: "-v"},
		{name: "unknown flag", args: []string{"a", "-x"}, refused: true},
		{name: "unknown flag that looks like a number", args: []string{"a", "why", "-5"}, refused: true},
		{name: "help", args: []string{"a", "-h"}, refused: true},
		{name: "a flag without its value", args: []string{"a", "--namespace"}, refused: true},
		{name: "a boolean flag with a bad value", args: []string{"-v=perhaps"}, refused: true},
		{name: "bad flag syntax", args: []string{"---v"}, refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			namespace := fs.String("namespace", "", "")
			verbose := fs.Bool("v", false, "")
			words, ok := positional(fs, tt.args)
			if ok == tt.refused {
				t.Fatalf("ok = %v, words = %q", ok, words)
			}
			if tt.refused {
				return
			}
			if !slices.Equal(words, tt.words) {
				t.Errorf("words = %q, want %q", words, tt.words)
			}
			if *namespace != tt.namespace || *verbose != tt.verbose {
				t.Errorf("namespace = %q, v = %v, want %q, %v", *namespace, *verbose, tt.namespace, tt.verbose)
			}
		})
	}
}
