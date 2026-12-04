package demo_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/demo"
	"github.com/meal/olorin/internal/investigate"
)

func load(t *testing.T, dir string) *investigate.Knowledge {
	t.Helper()
	k, err := investigate.LoadKnowledge(dir)
	if err != nil {
		t.Fatalf("LoadKnowledge(%s): %v", dir, err)
	}
	return k
}

// TestDemoKnowledgeIsLive: the demo knowledge carries the fields a live
// operator needs and applies to the demo service.
func TestDemoKnowledgeIsLive(t *testing.T) {
	k := load(t, "knowledge")
	cfg := &config.Config{Sources: []config.Source{{
		Name:     "grafana-staging",
		Services: []config.Service{{Name: "demo-worker", Namespace: "staging-demo", Deployment: "demo-worker"}},
	}}}
	if err := investigate.CheckApplicable(k, cfg, logr.Discard()); err != nil {
		t.Fatal(err)
	}
}

var demoToken = regexp.MustCompile(`demo_[a-z_]+`)

// exportedFamilies returns the metric families of a fresh backend, read from
// the HTTP exposition's "# TYPE <family> <type>" lines. A counter's family
// keeps its _total suffix; a histogram's family has no _bucket, _sum or
// _count suffix. A query names a histogram by its _bucket series, so the
// suffix is removed from expression tokens before comparing.
func exportedFamilies(t *testing.T) map[string]bool {
	t.Helper()
	srv := httptest.NewServer(demo.NewBackend(demo.Options{}).Handler())
	defer srv.Close()
	post := func(path string) {
		resp, err := http.Post(srv.URL+path, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	// one enqueue, one dequeue and one acquire give every family a sample
	post("/enqueue")
	post("/dequeue?worker=w1")
	post("/pool/acquire?client=worker&holder=w1&wait=0s")

	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	fams := map[string]bool{}
	for _, line := range strings.Split(string(body), "\n") {
		if f := strings.Fields(line); len(f) == 4 && f[0] == "#" && f[1] == "TYPE" {
			fams[f[2]] = true
		}
	}
	if len(fams) == 0 {
		t.Fatalf("no metric families in exposition:\n%s", body)
	}
	return fams
}

// TestDemoQueriesUseExportedMetrics: no query names a metric the demo
// backend does not export, and no exported metric goes unused.
func TestDemoQueriesUseExportedMetrics(t *testing.T) {
	fams := exportedFamilies(t)
	used := map[string]bool{}
	for _, q := range load(t, "knowledge").Catalog.Queries() {
		for _, tok := range demoToken.FindAllString(q.Expr, -1) {
			name := strings.TrimSuffix(tok, "_bucket")
			if !fams[name] {
				t.Errorf("query %s uses %s, which the demo backend does not export", q.ID, name)
			}
			used[name] = true
		}
	}
	var unused []string
	for f := range fams {
		if !used[f] {
			unused = append(unused, f)
		}
	}
	sort.Strings(unused)
	if len(unused) > 0 {
		t.Errorf("exported metrics used by no query: %v", unused)
	}
}

// TestDemoAndTestCataloguesAgree: where both catalogues define a query, they
// define the same one.
func TestDemoAndTestCataloguesAgree(t *testing.T) {
	demoCat := load(t, "knowledge").Catalog
	testCat := load(t, "../../internal/investigate/testdata/knowledge").Catalog
	shared := 0
	for _, d := range demoCat.Queries() {
		x, ok := testCat.Query(d.ID)
		if !ok {
			continue
		}
		shared++
		if d.Source != x.Source || d.Expr != x.Expr || d.Read != x.Read || d.Unit != x.Unit || d.Aggregate != x.Aggregate ||
			d.Shape != x.Shape || d.By != x.By {
			t.Errorf("query %s differs:\n demo: %+v\n test: %+v", d.ID, d, x)
		}
	}
	if shared == 0 {
		t.Error("the catalogues share no query")
	}
}

// TestAdvisorScenariosMatchCatalogue: the advisor scenarios offer only
// catalogue entries, with the catalogue's descriptions and in catalogue order,
// and describe their records as the catalogue does.
func TestAdvisorScenariosMatchCatalogue(t *testing.T) {
	cat := load(t, "knowledge").Catalog
	position := map[string]int{}
	for i, q := range cat.Queries() {
		position[q.ID] = i
	}
	paths, err := filepath.Glob("../../testdata/advisor/scenarios/*.json")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	type entry struct {
		ID          string `json:"id"`
		QueryID     string `json:"queryID"`
		Description string `json:"description"`
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			Evidence []entry `json:"evidence"`
			Unread   []entry `json:"unread"`
		}
		if err := json.Unmarshal(data, &s); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		last := -1
		for _, u := range s.Unread {
			q, ok := cat.Query(u.ID)
			switch {
			case !ok:
				t.Errorf("%s: unread %s is not in the catalogue", p, u.ID)
				continue
			case u.Description != q.Description:
				t.Errorf("%s: unread %s described as %q, catalogue says %q", p, u.ID, u.Description, q.Description)
			case position[u.ID] <= last:
				t.Errorf("%s: unread %s is out of catalogue order", p, u.ID)
			}
			last = position[u.ID]
		}
		for _, e := range s.Evidence {
			if q, ok := cat.Query(e.QueryID); !ok || e.Description != q.Description {
				t.Errorf("%s: record %s (%s) described as %q, not as in the catalogue", p, e.ID, e.QueryID, e.Description)
			}
		}
	}
}
