package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/meal/olorin/internal/yamlfile"
)

// Sources a live query may read from.
const (
	SourcePrometheus = "prometheus"
	SourceKubernetes = "kubernetes"
)

// DefaultMaxAge is how old the newest sample may be, relative to the end of
// the window, for a measurement to count as the current state. An older
// series is reported as missing rather than passed off as current.
const DefaultMaxAge = 2 * time.Minute

// Query is one catalogue entry: a fixed ID, unit and aggregate. Source, Expr
// and Read matter only to live collection; the replay ignores them.
type Query struct {
	ID          string `yaml:"id"`
	Unit        string `yaml:"unit"`
	Aggregate   string `yaml:"aggregate"`
	Series      string `yaml:"series"` // series to read; defaults to ID
	Description string `yaml:"description"`
	Source      string `yaml:"source"`
	Expr        string `yaml:"expr"` // PromQL template with {{namespace}}, {{service}}, {{deployment}}
	Read        string `yaml:"read"` // what a kubernetes query reads: one of KubernetesReads
	// Shape is "" or "scalar" (one value) or "table" (rows). A Prometheus
	// table has one row per series, labelled by the By label. A Kubernetes
	// table is a read that yields rows (IsTableRead); the read names them,
	// so it takes no By.
	Shape string `yaml:"shape"`
	By    string `yaml:"by"`
	// MaxAge comes from the `maxAge` key; DefaultMaxAge when absent.
	MaxAge time.Duration `yaml:"-"`
}

// IsTable reports whether the query yields rows rather than one value.
func (q Query) IsTable() bool { return q.Shape == ShapeTable }

// Query shapes.
const (
	ShapeScalar = "scalar"
	ShapeTable  = "table"
)

var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// checkShape applies the rules for shape and by. That a read which yields
// rows must be a table is left to CheckLive: a catalogue that is only
// replayed may leave its live fields unfinished.
func (q Query) checkShape() error {
	switch q.Shape {
	case "", ShapeScalar:
		if q.By != "" {
			return fmt.Errorf("query %q: by needs shape: table", q.ID)
		}
	case ShapeTable:
		if q.Source == SourceKubernetes {
			switch {
			case !IsTableRead(q.Read):
				return fmt.Errorf("query %q: shape table on source kubernetes needs a read that yields rows; read %q does not", q.ID, q.Read)
			case q.By != "":
				return fmt.Errorf("query %q: read %q names its own rows and takes no by", q.ID, q.Read)
			}
			return nil
		}
		switch {
		case q.By == "":
			return fmt.Errorf("query %q: shape table needs by", q.ID)
		case !labelName.MatchString(q.By):
			return fmt.Errorf("query %q: by %q is not a Prometheus label name", q.ID, q.By)
		case q.Source != "" && q.Source != SourcePrometheus:
			return fmt.Errorf("query %q: shape table is only supported for source prometheus and the kubernetes reads that yield rows", q.ID)
		}
	default:
		return fmt.Errorf("query %q: unknown shape %q, want scalar or table", q.ID, q.Shape)
	}
	return nil
}

// Catalog is the set of queries an installation allows.
type Catalog struct {
	byID     map[string]Query
	order    []string
	revision string
}

var aggregates = map[string]bool{"first": true, "last": true, "min": true, "max": true, "avg": true}

// LoadCatalog reads a query catalogue file.
func LoadCatalog(path string) (*Catalog, error) {
	var doc struct {
		Queries []struct {
			Query  `yaml:",inline"`
			MaxAge string `yaml:"maxAge"`
		} `yaml:"queries"`
	}
	if err := yamlfile.Load(path, &doc); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	sum := sha256.Sum256(data)
	c := &Catalog{
		byID:     make(map[string]Query, len(doc.Queries)),
		revision: "sha256:" + hex.EncodeToString(sum[:])[:12],
	}
	for _, raw := range doc.Queries {
		q := raw.Query
		switch {
		case q.ID == "":
			return nil, fmt.Errorf("%s: query without id", path)
		case strings.HasPrefix(q.ID, ReservedPrefix):
			// The built-in triage queries own these IDs; a brief tells a
			// triage record from a catalogue one by its query ID.
			return nil, fmt.Errorf("%s: query %q: IDs starting with %q are reserved for the built-in triage reads", path, q.ID, ReservedPrefix)
		case q.Unit == "":
			return nil, fmt.Errorf("%s: query %q has no unit", path, q.ID)
		case !aggregates[q.Aggregate]:
			return nil, fmt.Errorf("%s: query %q has unknown aggregate %q", path, q.ID, q.Aggregate)
		}
		if err := q.checkShape(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if _, dup := c.byID[q.ID]; dup {
			return nil, fmt.Errorf("%s: duplicate query %q", path, q.ID)
		}
		q.MaxAge = DefaultMaxAge
		if raw.MaxAge != "" {
			d, err := time.ParseDuration(raw.MaxAge)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("%s: query %q has invalid maxAge %q", path, q.ID, raw.MaxAge)
			}
			q.MaxAge = d
		}
		if q.Series == "" {
			q.Series = q.ID
		}
		c.byID[q.ID] = q
		c.order = append(c.order, q.ID)
	}
	return c, nil
}

// Query returns the catalogue entry for id.
func (c *Catalog) Query(id string) (Query, bool) {
	q, ok := c.byID[id]
	return q, ok
}

// Queries returns the catalogue entries in file order.
func (c *Catalog) Queries() []Query {
	out := make([]Query, 0, len(c.order))
	for _, id := range c.order {
		out = append(out, c.byID[id])
	}
	return out
}

// WorkloadQueries returns the kubernetes entries whose read is a workload
// read (IsWorkloadRead), in file order: the ones the operator may only read
// with triage enabled, because the permissions to list pods, ReplicaSets and
// autoscalers come with it.
func (c *Catalog) WorkloadQueries() []Query {
	var out []Query
	for _, id := range c.order {
		if q := c.byID[id]; q.Source == SourceKubernetes && IsWorkloadRead(q.Read) {
			out = append(out, q)
		}
	}
	return out
}

// Revision identifies the catalogue file's exact content: "sha256:" and the
// first 12 hex digits of the digest of its bytes.
func (c *Catalog) Revision() string { return c.revision }

var placeholder = regexp.MustCompile(`\{\{[^{}]*\}\}`)

var knownPlaceholders = map[string]bool{"{{namespace}}": true, "{{service}}": true, "{{deployment}}": true}

// strayBraces returns the offset of the first "{{" that does not start a
// known placeholder or "}}" that does not end one, or -1. Overlapping pairs
// count, so "{{namespace}}}" and "{{{namespace}}" are both refused.
func strayBraces(expr string) int {
	for i := 0; i+1 < len(expr); i++ {
		switch expr[i : i+2] {
		case "{{":
			if !knownAt(expr[i:], strings.HasPrefix) {
				return i
			}
		case "}}":
			if !knownAt(expr[:i+2], strings.HasSuffix) {
				return i
			}
		}
	}
	return -1
}

// knownAt reports whether at(s, p) holds for one of the known placeholders p.
func knownAt(s string, at func(s, p string) bool) bool {
	for p := range knownPlaceholders {
		if at(s, p) {
			return true
		}
	}
	return false
}

// CheckLive applies the rules only the operator needs: every query names a
// source, carries what that source reads and has a description. A kubernetes
// read that yields rows must have shape table; LoadCatalog has already
// refused a by on it, and shape table on any other kubernetes read. The
// error names the query.
func (c *Catalog) CheckLive() error {
	for _, id := range c.order {
		q := c.byID[id]
		switch q.Source {
		case SourcePrometheus:
			if q.Expr == "" {
				return fmt.Errorf("query %q: source prometheus needs expr", id)
			}
			if q.Read != "" {
				return fmt.Errorf("query %q: has both expr and read", id)
			}
			for _, p := range placeholder.FindAllString(q.Expr, -1) {
				if !knownPlaceholders[p] {
					return fmt.Errorf("query %q: unknown placeholder %s", id, p)
				}
			}
			if i := strayBraces(q.Expr); i >= 0 {
				return fmt.Errorf("query %q: %q at byte %d of expr is not part of {{namespace}}, {{service}} or {{deployment}}", id, q.Expr[i:i+2], i)
			}
		case SourceKubernetes:
			if q.Read == "" {
				return fmt.Errorf("query %q: source kubernetes needs read", id)
			}
			if q.Expr != "" {
				return fmt.Errorf("query %q: has both expr and read", id)
			}
			if !IsKubernetesRead(q.Read) {
				return fmt.Errorf("query %q: unknown read %q", id, q.Read)
			}
			if IsTableRead(q.Read) && !q.IsTable() {
				return fmt.Errorf("query %q: read %q yields rows and needs shape: table", id, q.Read)
			}
		case "":
			return fmt.Errorf("query %q: no source", id)
		default:
			return fmt.Errorf("query %q: unknown source %q", id, q.Source)
		}
		if q.Description == "" {
			// The description is what a brief shows for the measurement.
			return fmt.Errorf("query %q: no description", id)
		}
	}
	return nil
}

// Expand replaces the placeholders in the query's expression with the
// target's names. It is plain text replacement; names are validated where the
// configuration is loaded.
func (q Query) Expand(t Target) string {
	return strings.NewReplacer(
		"{{namespace}}", t.Namespace,
		"{{service}}", t.Service,
		"{{deployment}}", t.Deployment,
	).Replace(q.Expr)
}
