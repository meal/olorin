// Package playbook loads versioned procedures and decides, from evidence,
// which single next step a procedure allows.
package playbook

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/yamlfile"
	"go.yaml.in/yaml/v4"
)

// Playbook is a versioned procedure: what it applies to, which evidence it
// needs, when its action may be proposed and how the outcome is verified.
type Playbook struct {
	ID         string      `yaml:"id"`
	Version    int         `yaml:"version"`
	Match      MatchKeys   `yaml:"match"`
	Evidence   []string    `yaml:"evidence"`
	Impact     Impact      `yaml:"impact"`
	Hypothesis string      `yaml:"hypothesis"`
	Conditions []Condition `yaml:"conditions"`
	Action     Action      `yaml:"action"`
	Verify     Verify      `yaml:"verify"`

	Path     string `yaml:"-"` // file the playbook was loaded from
	Revision string `yaml:"-"` // content digest of that file, "sha256:<12 hex>"
}

// MatchKeys holds the explicit keys a playbook is selected by.
type MatchKeys struct {
	Alert   string `yaml:"alert"`
	Service string `yaml:"service"`
}

// Impact names the user-facing symptom and the evidence that quantifies it.
type Impact struct {
	Statement string `yaml:"statement"`
	Symptom   string `yaml:"symptom"`
	Baseline  string `yaml:"baseline"`
}

// Condition is one precondition of the action, checked against evidence.
type Condition struct {
	Evidence  string     `yaml:"evidence"`
	Op        string     `yaml:"op"`
	Threshold *float64   `yaml:"threshold"` // required; nil is rejected by Load
	Otherwise *Otherwise `yaml:"otherwise"`
}

// Otherwise says what to read, and what to suspect, when a condition fails.
type Otherwise struct {
	Query      string `yaml:"query"`
	Hypothesis string `yaml:"hypothesis"`
}

// Action is the single typed change a playbook may propose.
type Action struct {
	ID               string `yaml:"id"`
	Type             string `yaml:"type"`
	Target           string `yaml:"target"`
	From             int    `yaml:"from"`
	To               int    `yaml:"to"`
	RequiresApproval bool   `yaml:"requiresApproval"`
}

// Verify lists the checks that decide whether the action helped.
type Verify struct {
	Within string   `yaml:"within"`
	Checks []string `yaml:"checks"`
}

var ops = map[string]func(v, threshold float64) bool{
	"==": func(v, t float64) bool { return v == t },
	">=": func(v, t float64) bool { return v >= t },
	"<=": func(v, t float64) bool { return v <= t },
	">":  func(v, t float64) bool { return v > t },
	"<":  func(v, t float64) bool { return v < t },
}

// Load reads one playbook and checks every query it names against cat.
func Load(path string, cat *evidence.Catalog) (*Playbook, error) {
	var pb Playbook
	if err := yamlfile.Load(path, &pb); err != nil {
		return nil, err
	}
	// An omitted replica count must not silently mean zero.
	var present struct {
		Action struct {
			From *int `yaml:"from"`
			To   *int `yaml:"to"`
		} `yaml:"action"`
	}
	if err := yaml.Unmarshal(mustRead(path), &present); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if present.Action.From == nil || present.Action.To == nil {
		return nil, fmt.Errorf("%s: action needs explicit from and to", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	pb.Path = path
	pb.Revision = fmt.Sprintf("sha256:%x", sha256.Sum256(data))[:len("sha256:")+12]
	if err := pb.validate(cat); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &pb, nil
}

// mustRead returns the file's bytes, or nil if it cannot be read; Load has
// already read the file once and reports read errors itself.
func mustRead(path string) []byte {
	data, _ := os.ReadFile(path)
	return data
}

func (pb *Playbook) validate(cat *evidence.Catalog) error {
	if pb.ID == "" {
		return fmt.Errorf("playbook has no id")
	}
	if pb.Version < 1 {
		return fmt.Errorf("playbook %q has no version", pb.ID)
	}
	if pb.Match.Alert == "" || pb.Match.Service == "" {
		return fmt.Errorf("playbook %q must match on both alert and service", pb.ID)
	}
	act := pb.Action
	switch {
	case act.ID == "":
		return fmt.Errorf("playbook %q has no action id", pb.ID)
	case act.Type == "" || act.Target == "":
		return fmt.Errorf("action %q needs a type and a target", act.ID)
	case act.From == act.To || act.From < 0 || act.To < 0:
		return fmt.Errorf("action %q needs distinct, non-negative from and to", act.ID)
	case len(pb.Conditions) == 0:
		// Without conditions the action would be proposed on any evidence.
		return fmt.Errorf("action %q needs at least one condition", act.ID)
	}
	listed := make(map[string]bool, len(pb.Evidence))
	for _, id := range pb.Evidence {
		if listed[id] {
			return fmt.Errorf("evidence query %q is listed twice", id)
		}
		q, ok := cat.Query(id)
		if !ok {
			return fmt.Errorf("evidence query %q is not in the catalogue", id)
		}
		if q.IsTable() {
			// Conditions and impact compare one number; a table has none.
			// It may only be read as an otherwise.query.
			return fmt.Errorf("evidence query %q is a table and cannot be listed under evidence, in a condition or as impact evidence", id)
		}
		listed[id] = true
	}
	for _, id := range []string{pb.Impact.Symptom, pb.Impact.Baseline} {
		if !listed[id] {
			return fmt.Errorf("impact evidence %q is not listed under evidence", id)
		}
	}
	for _, c := range pb.Conditions {
		if !listed[c.Evidence] {
			return fmt.Errorf("condition evidence %q is not listed under evidence", c.Evidence)
		}
		if _, ok := ops[c.Op]; !ok {
			return fmt.Errorf("condition on %q has unknown op %q", c.Evidence, c.Op)
		}
		if c.Threshold == nil {
			// An omitted threshold must not silently mean zero.
			return fmt.Errorf("condition on %q has no threshold", c.Evidence)
		}
		if c.Otherwise != nil {
			if _, ok := cat.Query(c.Otherwise.Query); !ok {
				return fmt.Errorf("otherwise query %q is not in the catalogue", c.Otherwise.Query)
			}
		}
	}
	return nil
}

// LoadDir loads every *.yaml playbook in dir, in file name order.
func LoadDir(dir string, cat *evidence.Catalog) ([]*Playbook, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}
	sort.Strings(paths)
	var out []*Playbook
	seen := map[string]string{}
	for _, p := range paths {
		pb, err := Load(p, cat)
		if err != nil {
			return nil, err
		}
		if first, dup := seen[pb.ID]; dup {
			return nil, fmt.Errorf("playbook id %q is defined in both %s and %s", pb.ID, first, p)
		}
		seen[pb.ID] = p
		out = append(out, pb)
	}
	return out, nil
}

// Match returns the playbook whose explicit keys equal the alert's, or nil
// when none does; no match is a valid result. More than one match is an
// error: which procedure applies must never depend on file order.
func Match(pbs []*Playbook, alertname, service string) (*Playbook, error) {
	var found *Playbook
	for _, pb := range pbs {
		if pb.Match.Alert != alertname || pb.Match.Service != service {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("alert %q for service %q matches both playbook %q and %q",
				alertname, service, found.ID, pb.ID)
		}
		found = pb
	}
	return found, nil
}
