// Package investigate runs one investigation per firing Incident: it reads
// the evidence a matching playbook needs from live sources, evaluates the
// playbook and stores the result in status.investigation.
package investigate

import (
	"fmt"
	"path/filepath"
	"strconv"
	"unicode"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/playbook"
)

// Knowledge is the query catalogue and the playbooks, read once at start.
type Knowledge struct {
	Dir       string
	Catalog   *evidence.Catalog
	Playbooks []*playbook.Playbook
}

// LoadKnowledge reads dir/queries.yaml and the playbooks in dir/playbooks.
// Every catalogue entry must be answerable by a live source, and every text a
// brief prints must be one the renderer accepts.
func LoadKnowledge(dir string) (*Knowledge, error) {
	queries := filepath.Join(dir, "queries.yaml")
	cat, err := evidence.LoadCatalog(queries)
	if err != nil {
		return nil, err
	}
	if err := cat.CheckLive(); err != nil {
		return nil, fmt.Errorf("%s: %w", queries, err)
	}
	pbs, err := playbook.LoadDir(filepath.Join(dir, "playbooks"), cat)
	if err != nil {
		return nil, err
	}
	// The API server would reject every investigation of such a playbook.
	for _, pb := range pbs {
		if n := len(pb.Evidence); n > v1alpha1.MaxEvidenceRecords {
			return nil, fmt.Errorf("%s: playbook %q lists %d evidence queries; at most %d can be stored",
				pb.Path, pb.ID, n, v1alpha1.MaxEvidenceRecords)
		}
	}
	if err := checkTexts(queries, cat, pbs); err != nil {
		return nil, err
	}
	return &Knowledge{Dir: dir, Catalog: cat, Playbooks: pbs}, nil
}

// text is one knowledge string a brief prints. numbered texts become the
// impact, a fact label, a hypothesis or the next step's summary, where the
// renderer allows only numbers that are referenced measurements; at load
// there are none, so such a text may hold no number at all.
type text struct {
	field, value string
	numbered     bool
}

// checkTexts rejects knowledge a brief would refuse to render, so that
// `olorin brief` cannot fail on it during an incident. Every printed string
// must be printable; the numbered ones may hold no standalone number.
func checkTexts(queriesPath string, cat *evidence.Catalog, pbs []*playbook.Playbook) error {
	for _, q := range cat.Queries() {
		texts := []text{{"id", q.ID, false}, {"unit", q.Unit, false}, {"description", q.Description, true}}
		if err := checkText(texts); err != nil {
			return fmt.Errorf("%s: query %q: %w", queriesPath, q.ID, err)
		}
	}
	for _, pb := range pbs {
		texts := []text{
			{"file name", filepath.Base(pb.Path), false},
			{"id", pb.ID, false},
			{"impact.statement", pb.Impact.Statement, true},
			{"hypothesis", pb.Hypothesis, true},
			{"action.id", pb.Action.ID, false},
			{"action.type", pb.Action.Type, false},
			{"action.target", pb.Action.Target, false},
			{"verify.within", pb.Verify.Within, false},
		}
		for i, c := range pb.Conditions {
			if c.Otherwise != nil {
				texts = append(texts, text{"conditions[" + strconv.Itoa(i) + "].otherwise.hypothesis", c.Otherwise.Hypothesis, true})
			}
		}
		for i, check := range pb.Verify.Checks {
			texts = append(texts, text{"verify.checks[" + strconv.Itoa(i) + "]", check, false})
		}
		if err := checkText(texts); err != nil {
			return fmt.Errorf("%s: playbook %q: %w", pb.Path, pb.ID, err)
		}
	}
	return nil
}

func checkText(texts []text) error {
	for _, t := range texts {
		for _, r := range t.value {
			if !unicode.IsPrint(r) {
				return fmt.Errorf("%s contains the non-printable character %U: %q", t.field, r, t.value)
			}
		}
		if !t.numbered {
			continue
		}
		if nums := brief.Numbers(t.value); len(nums) > 0 {
			return fmt.Errorf("%s contains the number %s, which a brief may only print as a measurement: %q", t.field, nums[0], t.value)
		}
	}
	return nil
}
