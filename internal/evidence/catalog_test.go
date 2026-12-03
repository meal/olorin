package evidence

import (
	"os"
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
