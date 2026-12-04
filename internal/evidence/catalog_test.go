package evidence

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCatalogLiveFields(t *testing.T) {
	c, err := LoadCatalog("testdata/live-valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	q, _ := c.Query("queue.depth")
	if q.MaxAge != 90*time.Second || q.Source != SourcePrometheus || !strings.HasPrefix(q.Expr, "sum(") {
		t.Errorf("queue.depth = %+v", q)
	}
	k, _ := c.Query("worker.ready")
	if k.MaxAge != DefaultMaxAge || k.Read != "deployment.readyReplicas" {
		t.Errorf("worker.ready = %+v, want default maxAge %v", k, DefaultMaxAge)
	}
	_, err = LoadCatalog("testdata/live-bad-maxage.yaml")
	if err == nil || !strings.Contains(err.Error(), "queue.depth") {
		t.Errorf("maxAge: soon: err = %v, want an error naming the query", err)
	}
}

func TestLoadCatalogStaysLenientAboutLiveFields(t *testing.T) {
	for _, f := range []string{"live-no-source", "live-no-expr", "live-both", "live-bad-placeholder"} {
		if _, err := LoadCatalog("testdata/" + f + ".yaml"); err != nil {
			t.Errorf("%s: LoadCatalog = %v, want no error", f, err)
		}
	}
}

func TestCheckLive(t *testing.T) {
	cases := []struct{ file, want string }{
		{"live-no-source", "source"},
		{"live-unknown-source", "graphite"},
		{"live-no-expr", "expr"},
		{"live-no-read", "read"},
		{"live-unknown-read", "deployment.podCount"},
		{"live-bad-placeholder", "{{pod}}"},
		{"live-both", "both"},
		{"live-no-description", "description"},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			c, err := LoadCatalog("testdata/" + tc.file + ".yaml")
			if err != nil {
				t.Fatal(err)
			}
			err = c.CheckLive()
			if err == nil || !strings.Contains(err.Error(), "queue.depth") && !strings.Contains(err.Error(), "worker.ready") {
				t.Fatalf("CheckLive = %v, want an error naming the query", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("CheckLive = %v, want it to mention %q", err, tc.want)
			}
		})
	}
	c, err := LoadCatalog("testdata/live-valid.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckLive(); err != nil {
		t.Errorf("valid file: CheckLive = %v", err)
	}
}

// TestCheckLiveRejectsStrayBraces: after the three known placeholders, no
// "{{" or "}}" may be left in an expr, so a malformed placeholder can never
// reach Prometheus half-replaced.
func TestCheckLiveRejectsStrayBraces(t *testing.T) {
	catalogWith := func(t *testing.T, expr string) *Catalog {
		t.Helper()
		path := filepath.Join(t.TempDir(), "queries.yaml")
		doc := "queries:\n  - id: q\n    unit: s\n    aggregate: last\n    description: Q\n    source: prometheus\n    expr: " + strconv.Quote(expr) + "\n"
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadCatalog(path)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, expr := range []string{
		`x{namespace="{{pod}"}`,
		`x{namespace="{{namespace}}}"}`,
		`x{namespace="{{{namespace}}"}`,
		`x{namespace="{{"}`,
		`x{namespace="}}"}`,
		`x{a="{{ namespace }}"}`,
	} {
		t.Run(expr, func(t *testing.T) {
			if err := catalogWith(t, expr).CheckLive(); err == nil || !strings.Contains(err.Error(), `"q"`) {
				t.Errorf("CheckLive = %v, want an error naming the query", err)
			}
		})
	}
	for _, expr := range []string{
		`max(x{namespace="{{namespace}}"})`,
		`sum by (le) (rate(x{a="{{namespace}}",b="{{service}}",c="{{deployment}}"}[1m]))`,
		`x{a=~"a{2}"}`,
	} {
		t.Run("accepts "+expr, func(t *testing.T) {
			if err := catalogWith(t, expr).CheckLive(); err != nil {
				t.Errorf("CheckLive = %v", err)
			}
		})
	}
}

func TestExpand(t *testing.T) {
	tg := Target{Namespace: "staging-demo", Service: "demo-worker", Deployment: "demo-worker-d"}
	q := Query{Expr: `a{ns="{{namespace}}",s="{{service}}"} / b{d="{{deployment}}",ns="{{namespace}}"}`}
	want := `a{ns="staging-demo",s="demo-worker"} / b{d="demo-worker-d",ns="staging-demo"}`
	if got := q.Expand(tg); got != want {
		t.Errorf("Expand = %q, want %q", got, want)
	}
	if got := (Query{Expr: "sum(up)"}).Expand(tg); got != "sum(up)" {
		t.Errorf("no placeholders: Expand = %q", got)
	}
}

func TestRevision(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) *Catalog {
		p := dir + "/q.yaml"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadCatalog(p)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	const body = "queries:\n  - {id: a, unit: u, aggregate: last}\n"
	r1, r2 := write(body).Revision(), write(body).Revision()
	if r1 != r2 || !strings.HasPrefix(r1, "sha256:") || len(r1) != len("sha256:")+12 {
		t.Errorf("revisions %q %q: want equal, sha256: plus 12 hex", r1, r2)
	}
	if r3 := write(strings.Replace(body, "id: a", "id: b", 1)).Revision(); r3 == r1 {
		t.Errorf("one byte changed but revision stayed %q", r1)
	}
}

// shapeCatalog writes a one-query catalogue with the given extra YAML lines.
func shapeCatalog(t *testing.T, source string, extra ...string) string {
	t.Helper()
	body := "queries:\n  - id: db.by_client\n    description: Connections by client\n    unit: connections\n    aggregate: last\n"
	if source == SourceKubernetes {
		body += "    source: kubernetes\n    read: deployment.readyReplicas\n"
	} else {
		body += "    source: prometheus\n    expr: sum by (client) (conns{namespace=\"{{namespace}}\"})\n"
	}
	for _, l := range extra {
		body += "    " + l + "\n"
	}
	path := filepath.Join(t.TempDir(), "queries.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCatalogTableShape(t *testing.T) {
	c, err := LoadCatalog(shapeCatalog(t, SourcePrometheus, "shape: table", "by: client"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckLive(); err != nil {
		t.Fatal(err)
	}
	q, _ := c.Query("db.by_client")
	if !q.IsTable() || q.By != "client" || q.Shape != "table" {
		t.Errorf("query = %+v, want a table by client", q)
	}
	for _, shape := range []string{"", "shape: scalar"} {
		lines := []string{}
		if shape != "" {
			lines = append(lines, shape)
		}
		c, err := LoadCatalog(shapeCatalog(t, SourcePrometheus, lines...))
		if err != nil {
			t.Fatal(err)
		}
		if q, _ := c.Query("db.by_client"); q.IsTable() {
			t.Errorf("%q: IsTable() = true, want false", shape)
		}
	}
}

func TestCatalogRejectsBadShape(t *testing.T) {
	cases := []struct {
		name, source string
		extra        []string
		field        string
	}{
		{"unknown shape", SourcePrometheus, []string{"shape: grid", "by: client"}, "shape"},
		{"table without by", SourcePrometheus, []string{"shape: table"}, "by"},
		{"by without table", SourcePrometheus, []string{"by: client"}, "by"},
		{"by with scalar", SourcePrometheus, []string{"shape: scalar", "by: client"}, "by"},
		{"table on kubernetes", SourceKubernetes, []string{"shape: table", "by: client"}, "shape"},
		{"by is not a label name", SourcePrometheus, []string{"shape: table", `by: "1client"`}, "by"},
		{"by with a dash", SourcePrometheus, []string{"shape: table", "by: my-label"}, "by"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadCatalog(shapeCatalog(t, tc.source, tc.extra...))
			if err == nil || !strings.Contains(err.Error(), "db.by_client") || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("err = %v, want an error naming db.by_client and %q", err, tc.field)
			}
		})
	}
}
