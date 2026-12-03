// Package investigate runs one investigation per firing Incident: it reads
// the evidence a matching playbook needs from live sources, evaluates the
// playbook and stores the result in status.investigation.
package investigate

import (
	"fmt"
	"path/filepath"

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
// Every catalogue entry must be answerable by a live source.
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
	return &Knowledge{Dir: dir, Catalog: cat, Playbooks: pbs}, nil
}
