// Package skills_test keeps the agent skills in this directory true to the
// code they describe.
package skills_test

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"go.yaml.in/yaml/v4"

	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/playbook"
)

const skill = "olorin-playbook"

func read(t *testing.T, elem ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// frontmatter splits SKILL.md into its YAML header and its body.
func frontmatter(t *testing.T) (header map[string]string, body string) {
	t.Helper()
	text := read(t, skill, "SKILL.md")
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		t.Fatal("SKILL.md does not start with a frontmatter block")
	}
	head, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		t.Fatal("SKILL.md's frontmatter block is not closed")
	}
	if err := yaml.Unmarshal([]byte(head), &header); err != nil {
		t.Fatalf("frontmatter: %v", err)
	}
	return header, body
}

// TestFrontmatterFollowsTheSkillSpecification: the limits of the Agent Skills
// specification (agentskills.io), which Claude Code and Codex both read.
func TestFrontmatterFollowsTheSkillSpecification(t *testing.T) {
	header, body := frontmatter(t)
	if header["name"] != skill {
		t.Errorf("name is %q; it must equal the directory name %q", header["name"], skill)
	}
	if !regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`).MatchString(header["name"]) || len(header["name"]) > 64 {
		t.Errorf("name %q must be at most 64 lowercase letters, digits and single hyphens", header["name"])
	}
	if n := len(header["description"]); n == 0 || n > 1024 {
		t.Errorf("description has %d characters, want 1 to 1024", n)
	}
	if n := len(header["compatibility"]); n > 500 {
		t.Errorf("compatibility has %d characters, want at most 500", n)
	}
	allowed := map[string]bool{"name": true, "description": true, "license": true, "compatibility": true}
	for key := range header {
		if !allowed[key] {
			t.Errorf("frontmatter key %q is not one both tools are known to accept", key)
		}
	}
	if n := strings.Count(body, "\n"); n > 500 {
		t.Errorf("SKILL.md's body has %d lines, want at most 500", n)
	}
}

var link = regexp.MustCompile(`\]\(([^)#]+)[^)]*\)`)

// TestEveryLinkedFileExists: a skill's files are found by the relative paths
// its text gives.
func TestEveryLinkedFileExists(t *testing.T) {
	for _, name := range []string{"SKILL.md", filepath.Join("references", "format.md")} {
		for _, m := range link.FindAllStringSubmatch(read(t, skill, name), -1) {
			if strings.Contains(m[1], "://") {
				continue
			}
			target := filepath.Join(skill, filepath.Dir(name), m[1])
			if _, err := os.Stat(target); err != nil {
				t.Errorf("%s links to %s: %v", name, m[1], err)
			}
		}
	}
}

// TestTheExampleIsValidKnowledge: the example an agent copies from loads the
// way the operator loads it and applies to the configuration beside it.
func TestTheExampleIsValidKnowledge(t *testing.T) {
	dir := filepath.Join(skill, "assets", "example")
	k, err := investigate.LoadKnowledge(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(k.Playbooks) != 1 {
		t.Fatalf("the example has %d playbooks, want 1", len(k.Playbooks))
	}
	cfg, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := investigate.CheckApplicable(k, cfg, logr.Discard()); err != nil {
		t.Fatal(err)
	}
	pb := k.Playbooks[0]
	svc, ok := cfg.Sources[0].Service(pb.Match.Service)
	if !ok || svc.Namespace+"/"+svc.Deployment != pb.Action.Target {
		t.Errorf("the example's configuration does not give service %q the target %s", pb.Match.Service, pb.Action.Target)
	}
	// The example shows each kind of entry the reference describes.
	var table, kubernetes bool
	for _, q := range k.Catalog.Queries() {
		table = table || q.IsTable()
		kubernetes = kubernetes || q.Source == evidence.SourceKubernetes
	}
	if !table || !kubernetes {
		t.Errorf("the example catalogue needs a table query (%v) and a kubernetes query (%v)", table, kubernetes)
	}
}

// yamlKeys returns the YAML keys of t and of the structs it holds.
func yamlKeys(t reflect.Type) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var keys []string
	for i := range t.NumField() {
		f := t.Field(i)
		key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if key == "" || key == "-" {
			continue
		}
		keys = append(keys, key)
		keys = append(keys, yamlKeys(f.Type)...)
	}
	return keys
}

// TestTheReferenceNamesEveryKey: a key added to the playbook or the catalogue
// must reach the reference an agent writes from.
func TestTheReferenceNamesEveryKey(t *testing.T) {
	ref := read(t, skill, "references", "format.md")
	keys := append(yamlKeys(reflect.TypeFor[playbook.Playbook]()), yamlKeys(reflect.TypeFor[evidence.Query]())...)
	keys = append(keys, "maxAge") // read beside Query by the catalogue loader
	if len(keys) < 25 {
		t.Fatalf("found only %d keys; the structs are not being walked", len(keys))
	}
	named := regexp.MustCompile("`[^`]*`")
	var words []string
	for _, span := range named.FindAllString(ref, -1) {
		words = append(words, regexp.MustCompile(`[A-Za-z]+`).FindAllString(span, -1)...)
	}
	have := map[string]bool{}
	for _, w := range words {
		have[w] = true
	}
	for _, key := range keys {
		if !have[key] {
			t.Errorf("references/format.md does not name the key %q", key)
		}
	}
}

// TestTheReferenceListsEveryAllowedValue: the values the loader accepts, found
// by asking the loader.
func TestTheReferenceListsEveryAllowedValue(t *testing.T) {
	ref := read(t, skill, "references", "format.md")
	example := filepath.Join(skill, "assets", "example")
	queries := read(t, example, "queries.yaml")
	pb := read(t, example, "playbooks", "checkout.api-capacity.yaml")

	loads := func(queries, pb string) bool {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "playbooks"), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{"queries.yaml": queries, filepath.Join("playbooks", "p.yaml"): pb} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := investigate.LoadKnowledge(dir)
		return err == nil
	}
	swap := func(text, old, new string) string {
		if !strings.Contains(text, old) {
			t.Fatalf("test setup: the example does not contain %q", old)
		}
		return strings.Replace(text, old, new, 1)
	}

	candidates := []struct {
		kind   string
		values []string
		with   func(v string) (queries, pb string)
	}{
		{"aggregate", []string{"first", "last", "min", "max", "avg", "sum", "median", "count", "mean", "rate"}, func(v string) (string, string) {
			return swap(queries, "aggregate: avg", "aggregate: "+v), pb
		}},
		// Every read the Kubernetes source answers, and some it does not. A
		// read that yields rows cannot stand in for the example's scalar (a
		// playbook lists that one as evidence), so it is tried as an entry of
		// its own, with the shape such a read needs.
		{"read", append(evidence.KubernetesReads(),
			"deployment.availableReplicas", "deployment.replicas", "pods.running", "pods.byPhase",
			"hpa.minReplicas", "rollout.revision", "events.byType",
		), func(v string) (string, string) {
			if evidence.IsTableRead(v) {
				return strings.TrimRight(queries, "\n") + "\n  - id: api.probe\n    unit: pods\n    aggregate: last\n" +
					"    description: Probe\n    source: kubernetes\n    read: " + v + "\n    shape: table\n", pb
			}
			return swap(queries, "read: deployment.readyReplicas", "read: "+v), pb
		}},
		{"op", []string{"==", ">=", "<=", ">", "<", "!=", "=", "=~"}, func(v string) (string, string) {
			return queries, swap(pb, `op: ">="`, `op: "`+v+`"`)
		}},
		{"placeholder", []string{"{{namespace}}", "{{service}}", "{{deployment}}", "{{pod}}", "{{cluster}}", "{{environment}}"}, func(v string) (string, string) {
			return swap(queries, `sum(rate(http_requests_total{namespace="{{namespace}}"`, `sum(rate(http_requests_total{namespace="`+v+`"`), pb
		}},
	}
	for _, c := range candidates {
		accepted := 0
		for _, v := range c.values {
			ok := loads(c.with(v))
			if ok {
				accepted++
			}
			if named := strings.Contains(ref, "`"+v+"`"); ok && !named {
				t.Errorf("the loader accepts %s %q; references/format.md does not list it", c.kind, v)
			} else if !ok && named {
				t.Errorf("references/format.md lists %s %q; the loader refuses it", c.kind, v)
			}
		}
		if accepted == 0 || accepted == len(c.values) {
			t.Errorf("%s: the loader accepted %d of %d candidates; the probe does not tell them apart", c.kind, accepted, len(c.values))
		}
	}
}

// TestTheReferenceQuotesRealErrors: each message the reference explains is
// one the loader or the validator still produces.
func TestTheReferenceQuotesRealErrors(t *testing.T) {
	ref := read(t, skill, "references", "format.md")
	_, table, ok := strings.Cut(ref, "## Errors and what they mean")
	if !ok {
		t.Fatal("references/format.md has no errors section")
	}
	var sources strings.Builder
	for _, pattern := range []string{
		filepath.Join("..", "internal", "playbook", "*.go"),
		filepath.Join("..", "internal", "evidence", "*.go"),
		filepath.Join("..", "internal", "investigate", "*.go"),
		filepath.Join("..", "cmd", "olorin", "*.go"),
	} {
		paths, err := filepath.Glob(pattern)
		if err != nil || len(paths) == 0 {
			t.Fatalf("no sources match %s (%v)", pattern, err)
		}
		for _, p := range paths {
			if !strings.HasSuffix(p, "_test.go") {
				sources.WriteString(read(t, p))
			}
		}
	}
	quoted := regexp.MustCompile("`([^`]+)`")
	checked := 0
	for _, line := range strings.Split(table, "\n") {
		cell, _, ok := strings.Cut(strings.TrimPrefix(line, "| "), " |")
		if !ok || !strings.HasPrefix(line, "| `") {
			continue
		}
		for _, m := range quoted.FindAllStringSubmatch(cell, -1) {
			checked++
			// The YAML library's wording, found by misspelling a key.
			if strings.Contains(m[1], "not found in type") {
				if err := misspelled(t); err == nil || !strings.Contains(err.Error(), m[1]) {
					t.Errorf("references/format.md explains the message %q; a misspelled key gives: %v", m[1], err)
				}
				continue
			}
			if !strings.Contains(sources.String(), m[1]) {
				t.Errorf("references/format.md explains the message %q, which no source file produces", m[1])
			}
		}
	}
	if checked < 10 {
		t.Errorf("checked only %d messages; the errors table is not being read", checked)
	}
}

// misspelled loads the example with requiresApproval written requireApproval
// and returns the loader's error.
func misspelled(t *testing.T) error {
	t.Helper()
	example := filepath.Join(skill, "assets", "example")
	pb := read(t, example, "playbooks", "checkout.api-capacity.yaml")
	if !strings.Contains(pb, "requiresApproval:") {
		t.Fatal("test setup: the example playbook has no requiresApproval")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "playbooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"queries.yaml":                       read(t, example, "queries.yaml"),
		filepath.Join("playbooks", "p.yaml"): strings.Replace(pb, "requiresApproval:", "requireApproval:", 1),
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := investigate.LoadKnowledge(dir)
	return err
}
