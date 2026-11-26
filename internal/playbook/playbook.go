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
	Threshold float64    `yaml:"threshold"`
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

func (pb *Playbook) validate(cat *evidence.Catalog) error {
	if pb.ID == "" {
		return fmt.Errorf("playbook has no id")
	}
	if pb.Action.ID == "" {
		return fmt.Errorf("playbook %q has no action id", pb.ID)
	}
	listed := make(map[string]bool, len(pb.Evidence))
	for _, id := range pb.Evidence {
		if _, ok := cat.Query(id); !ok {
			return fmt.Errorf("evidence query %q is not in the catalogue", id)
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
	for _, p := range paths {
		pb, err := Load(p, cat)
		if err != nil {
			return nil, err
		}
		out = append(out, pb)
	}
	return out, nil
}

// Match returns the first playbook whose explicit keys equal the alert's,
// or nil. No match is a valid result.
func Match(pbs []*Playbook, alertname, service string) *Playbook {
	for _, pb := range pbs {
		if pb.Match.Alert == alertname && pb.Match.Service == service {
			return pb
		}
	}
	return nil
}
