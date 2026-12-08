// Package site_test keeps the landing page honest: the briefs it shows must be
// the ones the replay prints, and the page must load nothing from elsewhere.
package site_test

import (
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/meal/olorin/internal/replay"
)

var (
	tagRE   = regexp.MustCompile(`<[^>]*>`)
	spaceRE = regexp.MustCompile(`\s+`)
	// A reference the browser fetches: src="..." or href="..." outside <a>.
	loadRE = regexp.MustCompile(`<(link|script|img|source|video|audio|iframe)\b[^>]*?\b(?:src|href)="([^"]*)"`)
	urlRE  = regexp.MustCompile(`url\(\s*["']?([^"')]+)["']?\s*\)`)
)

func readPage(t *testing.T) string {
	t.Helper()
	// The replay names its files relative to the repository root, and those
	// names appear in the brief.
	t.Chdir("..")
	b, err := os.ReadFile(filepath.Join("site", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// text returns what a reader sees of an HTML fragment, on one line.
func text(fragment string) string {
	s := html.UnescapeString(tagRE.ReplaceAllString(fragment, ""))
	return strings.TrimSpace(spaceRE.ReplaceAllString(s, " "))
}

// article returns the <article> of one scenario.
func article(t *testing.T, page, scenario string) string {
	t.Helper()
	start := strings.Index(page, `data-scenario="`+scenario+`"`)
	if start < 0 {
		t.Fatalf("no article for scenario %q", scenario)
	}
	end := strings.Index(page[start:], "</article>")
	if end < 0 {
		t.Fatalf("article for scenario %q is not closed", scenario)
	}
	return page[start : start+end]
}

func TestBriefsMatchTheReplay(t *testing.T) {
	page := readPage(t)
	cfg := replay.DefaultConfig()
	scenarios, err := replay.Scenarios(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(scenarios) == 0 {
		t.Fatal("the replay has no scenarios")
	}
	if got := strings.Count(page, `data-scenario="`); got != len(scenarios) {
		t.Errorf("the page shows %d scenarios, the replay has %d", got, len(scenarios))
	}
	for _, s := range scenarios {
		t.Run(s, func(t *testing.T) {
			out, err := replay.Run(cfg, s)
			if err != nil {
				t.Fatal(err)
			}
			shown := text(article(t, page, s))
			evidence := false
			for _, line := range strings.Split(out, "\n") {
				want := strings.TrimSpace(spaceRE.ReplaceAllString(line, " "))
				if want == "" {
					continue
				}
				if evidence {
					// The page shows an evidence record up to its window;
					// the window and the source path are left out.
					before, _, found := strings.Cut(want, " window ")
					if !found {
						t.Errorf("evidence line without a window: %q", want)
					}
					want = before
				}
				if want == "Evidence:" {
					evidence = true
				}
				if !strings.Contains(shown, want) {
					t.Errorf("the page does not show this line of the replay:\n%s", want)
				}
			}
			if !evidence {
				t.Error("the replay printed no Evidence section")
			}
		})
	}
}

func TestEveryCitationHasItsRecord(t *testing.T) {
	page := readPage(t)
	citeRE := regexp.MustCompile(`class="cite" data-e="([^"]+)"`)
	for _, s := range []string{"worker-capacity", "db-saturation"} {
		a := article(t, page, s)
		cites := citeRE.FindAllStringSubmatch(a, -1)
		if len(cites) == 0 {
			t.Errorf("%s: no citations", s)
		}
		for _, m := range cites {
			if !strings.Contains(a, `class="rec" data-e="`+m[1]+`"`) {
				t.Errorf("%s: citation %s has no evidence record", s, m[1])
			}
		}
	}
}

func TestPageLoadsOnlyItsOwnFiles(t *testing.T) {
	page := readPage(t)
	var refs []string
	for _, m := range loadRE.FindAllStringSubmatch(page, -1) {
		if m[1] == "link" && strings.Contains(m[0], `rel="canonical"`) {
			continue
		}
		refs = append(refs, m[2])
	}
	for _, m := range urlRE.FindAllStringSubmatch(page, -1) {
		refs = append(refs, m[1])
	}
	if len(refs) == 0 {
		t.Fatal("found no references in the page; the patterns no longer match it")
	}
	for _, ref := range refs {
		if strings.HasPrefix(ref, "data:") {
			continue
		}
		if strings.Contains(ref, "//") || strings.HasPrefix(ref, "/") {
			t.Errorf("%q is not a relative path: the page must work under /olorin/ and at the domain root, and load nothing from another host", ref)
			continue
		}
		path := filepath.Join("site", ref)
		if ref == "demo.gif" {
			// `make site` copies the recording next to the page.
			path = filepath.Join("docs", "demo.gif")
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%q does not exist: %v", ref, err)
		}
	}
}
