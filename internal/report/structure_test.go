package report

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
)

var (
	headingLine   = regexp.MustCompile(`^(#{1,3}) (\S.*)$`)
	separatorLine = regexp.MustCompile(`^\|(---\|)+$`)
	fenceLine     = regexp.MustCompile("^(`{3,})text$")
)

// skeleton reads a report line by line, the way its own writer lays it out,
// and returns its block structure: one entry per line, such as "h2", "row 6",
// "item" or "code". Text does not appear in it, so two reports of the same
// incident that differ only in outside text have the same skeleton unless
// that text formed Markdown. It fails the test for any character outside a
// fenced block that Markdown or HTML would act on and that is not part of
// the layout.
func skeleton(t *testing.T, md string) []string {
	t.Helper()
	if !strings.HasSuffix(md, "\n") || strings.HasSuffix(md, "\n\n") {
		t.Errorf("the report does not end with exactly one newline: %q", md[max(0, len(md)-20):])
	}
	if !utf8.ValidString(md) {
		t.Error("the report is not valid UTF-8")
	}
	var out []string
	fence := 0 // backticks of the open fence
	blank := true
	for n, line := range strings.Split(strings.TrimSuffix(md, "\n"), "\n") {
		fail := func(format string, args ...any) {
			t.Helper()
			t.Errorf("line %d %q: %s", n+1, line, fmt.Sprintf(format, args...))
		}
		for _, r := range line {
			if !unicode.IsPrint(r) {
				fail("holds the unprintable %U", r)
			}
		}
		if fence > 0 {
			if closes(line, fence) {
				if line != strings.Repeat("`", fence) {
					fail("closes the fence but is not the closing line the report writes")
				}
				fence = 0
				out = append(out, "fence closed")
				continue
			}
			out = append(out, "code")
			continue
		}
		if line != strings.TrimRight(line, " ") {
			fail("ends with a space")
		}
		if line == "" {
			if blank {
				fail("is a second blank line in a row")
			}
			blank = true
			out = append(out, "")
			continue
		}
		blank = false

		// What is left of the line once its layout is taken off, and the
		// characters of the layout that may stay unescaped in it.
		rest, pipes := line, 0
		switch {
		case fenceLine.MatchString(line):
			fence = len(fenceLine.FindStringSubmatch(line)[1])
			out = append(out, "fence")
			continue
		case separatorLine.MatchString(line):
			out = append(out, fmt.Sprintf("separator %d", strings.Count(line, "|")-1))
			continue
		case strings.HasPrefix(line, "#"):
			m := headingLine.FindStringSubmatch(line)
			if m == nil {
				fail("starts with # but is not a heading the report writes")
				continue
			}
			out, rest = append(out, fmt.Sprintf("h%d", len(m[1]))), m[2]
		case strings.HasPrefix(line, "| ") && strings.HasSuffix(line, " |"):
			for _, c := range rawSpecials(line, "|") {
				if c == "|" {
					pipes++
				}
			}
			out = append(out, fmt.Sprintf("row %d", pipes-1))
		case strings.HasPrefix(line, "- "):
			out, rest = append(out, "item"), line[2:]
			if startsBlock(rest) {
				fail("opens a block inside the list item")
			}
		case strings.HasPrefix(line, "  - "):
			out, rest = append(out, "subitem"), line[4:]
			if startsBlock(rest) {
				fail("opens a block inside the list item")
			}
		default:
			out = append(out, "text")
			if startsBlock(line) {
				fail("opens a block")
			}
		}
		raw := rawSpecials(rest, "`*_[]#|~")
		if pipes > 0 {
			raw = slices.DeleteFunc(raw, func(s string) bool { return s == "|" })
		}
		if len(raw) > 0 {
			fail("leaves %q unescaped", raw)
		}
	}
	if fence > 0 {
		t.Error("the report ends inside a fenced block")
	}
	return out
}

// headings returns the heading lines of a report, outside fenced blocks.
func headings(t *testing.T, md string) []string {
	t.Helper()
	var out []string
	lines := strings.Split(md, "\n")
	for i, kind := range skeleton(t, md) {
		if strings.HasPrefix(kind, "h") {
			out = append(out, lines[i])
		}
	}
	return out
}

// plainString is the type of a field that holds free text. Fields of other
// string types hold one of a fixed set of values (a state, a phase, a step
// kind) and are left as they are.
var plainString = map[reflect.Type]bool{
	reflect.TypeFor[string]():              true,
	reflect.TypeFor[v1alpha1.LabelValue](): true,
}

// eachString calls edit on every non-empty free-text string reachable from
// v: fields, elements, map keys and values. skip names fields ("Type.Field")
// to leave alone.
func eachString(v reflect.Value, skip map[string]bool, edit func(string) string) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			eachString(v.Elem(), skip, edit)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Field(i); f.CanSet() && !skip[v.Type().Name()+"."+v.Type().Field(i).Name] {
				eachString(f, skip, edit)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			eachString(v.Index(i), skip, edit)
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		edited := reflect.MakeMap(v.Type())
		for _, key := range v.MapKeys() {
			k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			k.Set(key)
			e.Set(v.MapIndex(key))
			eachString(k, skip, edit)
			eachString(e, skip, edit)
			edited.SetMapIndex(k, e)
		}
		v.Set(edited)
	case reflect.String:
		if plainString[v.Type()] && v.Len() > 0 && v.CanSet() {
			v.SetString(edit(v.String()))
		}
	}
}

// eachTime calls edit on every time reachable from v.
func eachTime(v reflect.Value, edit func(time.Time) time.Time) {
	if v.Type() == reflect.TypeFor[time.Time]() {
		if v.CanSet() {
			v.Set(reflect.ValueOf(edit(v.Interface().(time.Time))))
		}
		return
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			eachTime(v.Elem(), edit)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Field(i); f.CanSet() {
				eachTime(f, edit)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			eachTime(v.Index(i), edit)
		}
	}
}

// enumFields are plain strings that select what the report shows instead of
// being shown; a payload in them would change the report by design.
var enumFields = map[string]bool{"Brief.TimelineState": true}

// wrapped returns the incident and brief with payload before and after every
// free-text string. Record IDs and the references to them get the same
// payload, so they still match.
func wrapped(inc *v1alpha1.Incident, b *brief.Brief, payload string) (*v1alpha1.Incident, *brief.Brief) {
	edit := func(s string) string { return payload + s + payload }
	eachString(reflect.ValueOf(inc), enumFields, edit)
	if b != nil {
		eachString(reflect.ValueOf(b), enumFields, edit)
	}
	return inc, b
}

// Whatever text an alert, an event, a log, a stored record or a model
// carries, the report of an incident has the same headings, tables, lists
// and fenced blocks as with harmless text: none of it forms Markdown or HTML.
func TestHostileTextKeepsTheStructure(t *testing.T) {
	fixtures := []struct {
		name string
		make func() (*v1alpha1.Incident, *brief.Brief)
	}{
		{"full", func() (*v1alpha1.Incident, *brief.Brief) { return fullIncident(), fullBrief() }},
		{"triage only", func() (*v1alpha1.Incident, *brief.Brief) { return triageIncident(), triageBrief() }},
		{"no investigation", func() (*v1alpha1.Incident, *brief.Brief) { return fullIncident(), nil }},
	}
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			// The benign run wraps the same strings in a harmless word, so
			// that the two differ only in what the payload is.
			inc, b := fx.make()
			inc, b = wrapped(inc, b, "zqj")
			base, err := Markdown(inc, b)
			if err != nil {
				t.Fatal(err)
			}
			want := skeleton(t, base)
			if n := strings.Count(base, "zqj"); n < 20 {
				t.Fatalf("the benign word reached the report only %d times; is outside text printed at all?\n%s", n, base)
			}
			for _, payload := range hostile {
				inc, b := fx.make()
				inc, b = wrapped(inc, b, payload)
				out, err := Markdown(inc, b)
				if err != nil {
					t.Errorf("payload %q: %v", payload, err)
					continue
				}
				if got := skeleton(t, out); !slices.Equal(got, want) {
					t.Errorf("payload %q changed the structure of the report:\n got %q\nwant %q\n%s", payload, got, want, out)
				}
			}
		})
	}
}
