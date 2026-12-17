package logs

import (
	"bufio"
	"cmp"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxLine is how much of one line is read, in bytes; the rest of a longer
	// line is read and thrown away.
	maxLine = 64 * 1024
	// redacted stands in for text that looks like a credential.
	redacted = "[redacted]"
)

// Reduce reads r line by line, to its end or its first read error, and
// returns how many lines it kept and their most frequent shapes, as the
// package comment describes: at most MaxPatterns, the largest group first
// and, among groups of one size, the one seen last first. Blank lines are not
// counted. Without a line it returns 0 and nil.
//
// It reads all of r, so the caller bounds r; a line is held up to 64 KiB.
func Reduce(r io.Reader) (lines int, patterns []Pattern) {
	return reduce(r, func() bool { return false })
}

// reduce is Reduce for a stream that a byte limit may have ended: when r
// ends inside a line, cutShort says whether the limit did that. The piece is
// then not a line of the log and is left out (unless it is a line cut at
// maxLine anyway): a cut line would make a group of its own, and a token cut
// short is not recognised as one.
func reduce(r io.Reader, cutShort func() bool) (lines int, patterns []Pattern) {
	type group struct {
		count  int
		last   int // number of the group's newest line
		sample string
	}
	groups := map[string]*group{}
	br := bufio.NewReaderSize(r, maxLine)
	for {
		raw, err := br.ReadSlice('\n')
		line, long := string(raw), false // raw is only valid until the next read
		for errors.Is(err, bufio.ErrBufferFull) {
			long = true
			_, err = br.ReadSlice('\n')
		}
		// A line counts when a newline ended it, when it was cut at maxLine,
		// or when the stream ended with it.
		if err == nil || long || (errors.Is(err, io.EOF) && !cutShort()) {
			if line = clean(line); line != "" {
				lines++
				line = redact(line)
				key := shape(line)
				g := groups[key]
				if g == nil {
					g = &group{}
					groups[key] = g
				}
				g.count, g.last, g.sample = g.count+1, lines, cut(line, MaxSample)
			}
		}
		if err != nil {
			break
		}
	}
	if len(groups) == 0 {
		return 0, nil
	}
	largest := make([]*group, 0, len(groups))
	for _, g := range groups {
		largest = append(largest, g)
	}
	// last differs between any two groups, so the order is total.
	slices.SortFunc(largest, func(a, b *group) int {
		return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(b.last, a.last))
	})
	largest = largest[:min(len(largest), MaxPatterns)]
	patterns = make([]Pattern, len(largest))
	for i, g := range largest {
		patterns[i] = Pattern{Count: g.count, Sample: g.sample}
	}
	return lines, patterns
}

var (
	// klogStamp is the head of a klog line, "E1217 10:00:00.000000": a
	// severity letter glued to the date, then the time. The letter is kept.
	klogStamp = regexp.MustCompile(`^([IWEF])\d{4} \d{2}:\d{2}:\d{2}\.\d+(?:\s+|$)`)

	// stamp is a leading timestamp and the separator after it.
	stamp = regexp.MustCompile(`^(?:` +
		// 2026-12-17T10:00:00.123Z, 2026-12-17 10:00:00,123 +0100 and
		// 2026/12/17 10:00:00; also in brackets or quotes and after logfmt's
		// time= or ts=.
		`(?:(?:time|ts|t)=)?["\[(]?\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?: ?(?:Z|UTC|[+-]\d{2}:?\d{2}))?["\])]?` +
		// syslog: Dec 17 10:00:00
		`|(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [ \d]\d \d{2}:\d{2}:\d{2}(?:[.,]\d+)?` +
		// 10:00:00.123
		`|\d{2}:\d{2}:\d{2}(?:[.,]\d+)?` +
		`)(?:(?:\s*[|:-])?\s+|$)`)
)

// clean makes a raw line fit to keep: invalid UTF-8 removed, every
// non-printable rune (control characters, line separators, bidi overrides,
// zero-width characters) a space, a leading timestamp dropped, no space at
// either end. It returns "" when nothing is left.
func clean(line string) string {
	line = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(line, "")))
	if m := klogStamp.FindStringSubmatch(line); m != nil {
		return strings.TrimSpace(m[1] + " " + line[len(m[0]):])
	}
	return line[len(stamp.FindString(line)):]
}

// quoted is a string in double or single quotes, with backslash escapes.
const quoted = `"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'`

var (
	// authValue is an Authorization header: the scheme and the credentials
	// after it go, or the whole quoted value.
	authValue = regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*)(?:` + quoted + `|\S+(?:\s+\S+)?)`)
	// bearerValue is the token after the word bearer.
	bearerValue = regexp.MustCompile(`(?i)(\bbearer\s+)\S+`)
	// keyValue is the value after password=, token= and secret=, also as the
	// end of a longer key (db_password=) and written as a quoted key with a
	// colon ("password": "…"), as JSON and Python print it.
	keyValue = regexp.MustCompile(`(?i)((?:password|token|secret)(?:["']?\s*=|["']\s*:)\s*)(?:` + quoted + `|\S+)`)
	// urlPassword is the password of a URL: scheme://user:password@host.
	urlPassword = regexp.MustCompile(`(://[^/\s:@]*:)[^/\s@]+@`)
	// tokenRun is a run long enough to be a key, a hash or a signed token.
	tokenRun = regexp.MustCompile(`[A-Za-z0-9+/=_-]{24,}`)
)

// redact replaces what looks like a credential in a cleaned line: the value
// after a telling key, then any run of 24 or more characters of
// [A-Za-z0-9+/=_-] that holds both a letter and a digit. It is a best
// effort: a secret that looks like neither stays.
func redact(line string) string {
	line = authValue.ReplaceAllString(line, "${1}"+redacted)
	line = bearerValue.ReplaceAllString(line, "${1}"+redacted)
	line = keyValue.ReplaceAllString(line, "${1}"+redacted)
	line = urlPassword.ReplaceAllString(line, "${1}"+redacted+"@")
	return tokenRun.ReplaceAllStringFunc(line, func(run string) string {
		if strings.ContainsFunc(run, isDigit) && strings.ContainsFunc(run, isLetter) {
			return redacted
		}
		return run
	})
}

func isDigit(r rune) bool  { return r >= '0' && r <= '9' }
func isLetter(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') }

// variable is what differs between lines that say the same thing: a UUID, a
// hexadecimal number (0x… or a word of hex digits with a digit in it) and
// any run of digits.
var variable = regexp.MustCompile(`(?i)\b[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\b` +
	`|\b0x[0-9a-f]+\b` +
	`|\b[0-9a-f]*[0-9][0-9a-f]*\b` +
	`|[0-9]+`)

// shape is the line with everything variable replaced by #: lines of one
// shape make one group.
func shape(line string) string { return variable.ReplaceAllString(line, "#") }

// cut cuts s to at most limit bytes on a rune boundary and drops a space the
// cut leaves at the end.
func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return strings.TrimRight(s[:limit], " ")
}
