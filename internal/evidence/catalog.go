package evidence

import (
	"fmt"

	"github.com/meal/olorin/internal/yamlfile"
)

// Query is one catalogue entry: a fixed ID, unit and aggregate.
type Query struct {
	ID          string `yaml:"id"`
	Unit        string `yaml:"unit"`
	Aggregate   string `yaml:"aggregate"`
	Series      string `yaml:"series"` // series to read; defaults to ID
	Description string `yaml:"description"`
}

// Catalog is the set of queries an installation allows.
type Catalog struct {
	byID map[string]Query
}

var aggregates = map[string]bool{"first": true, "last": true, "min": true, "max": true, "avg": true}

// LoadCatalog reads a query catalogue file.
func LoadCatalog(path string) (*Catalog, error) {
	var doc struct {
		Queries []Query `yaml:"queries"`
	}
	if err := yamlfile.Load(path, &doc); err != nil {
		return nil, err
	}
	c := &Catalog{byID: make(map[string]Query, len(doc.Queries))}
	for _, q := range doc.Queries {
		switch {
		case q.ID == "":
			return nil, fmt.Errorf("%s: query without id", path)
		case q.Unit == "":
			return nil, fmt.Errorf("%s: query %q has no unit", path, q.ID)
		case !aggregates[q.Aggregate]:
			return nil, fmt.Errorf("%s: query %q has unknown aggregate %q", path, q.ID, q.Aggregate)
		}
		if _, dup := c.byID[q.ID]; dup {
			return nil, fmt.Errorf("%s: duplicate query %q", path, q.ID)
		}
		if q.Series == "" {
			q.Series = q.ID
		}
		c.byID[q.ID] = q
	}
	return c, nil
}

// Query returns the catalogue entry for id.
func (c *Catalog) Query(id string) (Query, bool) {
	q, ok := c.byID[id]
	return q, ok
}
