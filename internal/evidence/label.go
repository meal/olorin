package evidence

import "strings"

// MaxLabel is the longest table row label, in bytes.
const MaxLabel = 63

// LabelChars is the set a row label is made of. Labels come from metric label
// values, which are untrusted text; this set keeps them from carrying
// punctuation that could pass for prose, structure or an instruction.
const LabelChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.:/-"

// IsLabelChar reports whether r belongs to LabelChars.
func IsLabelChar(r rune) bool { return r < 0x80 && strings.ContainsRune(LabelChars, r) }

// ValidLabel reports whether s is a well-formed row label: 1 to MaxLabel
// bytes, all of them LabelChars.
func ValidLabel(s string) bool {
	if s == "" || len(s) > MaxLabel {
		return false
	}
	for _, r := range s {
		if !IsLabelChar(r) {
			return false
		}
	}
	return true
}

// CleanLabel turns text into a row label: every rune outside LabelChars
// becomes "_" and the result is cut to MaxLabel bytes. ok is false when
// nothing of the text was a LabelChars character (including empty text), so
// the label would say nothing. s should already be printable text.
func CleanLabel(s string) (label string, ok bool) {
	var b strings.Builder
	for _, r := range s {
		if IsLabelChar(r) {
			ok = true
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	label = b.String()
	if len(label) > MaxLabel {
		label = label[:MaxLabel]
	}
	return label, ok
}
