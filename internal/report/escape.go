package report

import (
	"strings"
	"unicode"
)

// clean makes text from outside one printable line: invalid UTF-8 is
// removed and every rune that is not printable (control characters, line
// breaks, bidi overrides, zero-width and other format characters, spaces
// other than the ASCII one) becomes a space.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(s, ""))
}

// esc is the one way text from outside enters the report outside a fenced
// block. The result is a single line without spaces around it that a
// Markdown renderer shows as the cleaned text and nothing else:
//
//   - every character inline Markdown acts on gets a backslash: the
//     backslash itself, backticks, emphasis, brackets (links, images,
//     reference definitions), the number sign, the pipe of a table, the tilde;
//   - <, > and & become entities, so no HTML tag, comment, autolink or
//     entity of the text's own survives;
//   - what would open a block at the start of a line (a bullet, a thematic
//     break, a setext underline, an ordered-list marker) is escaped there;
//   - a bare address is not linked by a renderer that has GitHub's
//     extensions: the colon of "://" and the dot after "www" are written as
//     entities, and at signs in front of anything but a space go in a code
//     span. An entity or a backslash does not stop the mail link, because
//     the renderer looks for it in the text it has already decoded; and
//     without this the backslashes above would end up inside the link.
//
// It does not shorten the text: the stored fields are bounded where they are
// written.
func esc(s string) string {
	s = strings.TrimSpace(clean(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + len(s)/8)

	// The ordered-list marker, if the text starts with one: digits, then
	// "." or ")", then a space or the end.
	marker := 0
	for marker < len(s) && s[marker] >= '0' && s[marker] <= '9' {
		marker++
	}
	if marker == 0 || marker == len(s) || (s[marker] != '.' && s[marker] != ')') ||
		(marker+1 < len(s) && s[marker+1] != ' ') {
		marker = -1
	}

	// Every character handled here is ASCII, so the bytes of longer runes
	// pass through untouched.
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\', '`', '*', '_', '[', ']', '#', '|', '~':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '&':
			b.WriteString("&amp;")
		case '-', '+', '=':
			if i == 0 {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
		case '.', ')':
			switch {
			case i == marker:
				b.WriteByte('\\')
				b.WriteByte(c)
			case c == '.' && i >= 3 && strings.EqualFold(s[i-3:i], "www"):
				b.WriteString("&#46;")
			default:
				b.WriteByte(c)
			}
		case ':':
			if strings.HasPrefix(s[i+1:], "//") {
				b.WriteString("&#58;")
			} else {
				b.WriteByte(c)
			}
		case '@':
			// The whole run goes in one span: two spans next to each other
			// would read as one that holds backticks.
			end := i + 1
			for end < len(s) && s[end] == '@' {
				end++
			}
			if end < len(s) && s[end] != ' ' {
				b.WriteString("`" + s[i:end] + "`")
			} else {
				b.WriteString(s[i:end])
			}
			i = end - 1
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// fenced puts lines of untrusted text in a fenced code block, where nothing
// is Markdown or HTML. Each line is cleaned to one line, so it cannot start
// another, and the fence is longer than any run of backticks in the content,
// so no line can close it. There is no trailing newline.
func fenced(lines []string) string {
	fence := 3
	body := make([]string, len(lines))
	for i, l := range lines {
		l = strings.TrimRight(clean(l), " ")
		body[i] = l
		run := 0
		for j := range len(l) {
			if l[j] != '`' {
				run = 0
				continue
			}
			if run++; run >= fence {
				fence = run + 1
			}
		}
	}
	ticks := strings.Repeat("`", fence)
	return ticks + "text\n" + strings.Join(append(body, ticks), "\n")
}
