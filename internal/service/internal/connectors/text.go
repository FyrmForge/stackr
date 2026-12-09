package connectors

import (
	"strings"
	"unicode"
)

// PlainText is s as plain text from an outside connector: trimmed, control
// characters become spaces, and format characters (bidi overrides, zero
// width joiners) and line and paragraph separators are dropped.
func PlainText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}
