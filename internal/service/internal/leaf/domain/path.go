package domain

import (
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// pathMarks are the characters Caddy's path matcher or a URL gives a meaning
// of their own; a row's path may hold none of them.
const pathMarks = "*?#[]\\%{}"

// CleanPath is the one form of a row's path: "" for the whole host, else
// /a/b with no trailing slash, doubled slash or dot segment. Caddy compares
// a path as written, so /admin/ would leave /admin and /admin/x open. What
// cannot be cleaned (a mark Caddy reads as a pattern, a control character) is
// an error. Case is kept; PathKey compares it away.
func CleanPath(p string) (string, error) {
	p = strings.Trim(p, " \t\r\n")
	if p == "" || p == "/" {
		return "", nil
	}
	// Escapes are read first: /my%20app is the path "/my app", which Caddy
	// compares to the decoded request path.
	d, err := url.PathUnescape(p)
	// A path that is not UTF-8 or starts or ends in a space (NBSP included) does
	// not survive the config's JSON or a trim: the row would guard another path.
	if err != nil || !strings.HasPrefix(d, "/") || strings.ContainsAny(d, pathMarks) || strings.IndexFunc(d, unicode.IsControl) >= 0 ||
		!utf8.ValidString(d) || strings.TrimSpace(d) != d {
		return "", errs.Invalidf("path", "a path starts with / and has no marks like * ? # [ ] \\ %% { }")
	}
	if c := path.Clean(d); c != "/" {
		return c, nil
	}
	return "", nil
}

// PathKey is a path as Caddy compares it: cleaned and lower case. A path that
// cannot be cleaned is compared as written.
func PathKey(p string) string {
	c, err := CleanPath(p)
	if err != nil {
		c = strings.TrimSpace(p)
	}
	return strings.ToLower(c)
}

// HeldPath is how wide a stored path that cannot be cleaned is held (503):
// it is cut at the first ? or # (what a URL calls the query), and when
// something Caddy reads as a pattern is left, back to the segment before
// it. A row that was meant to protect /adm[in] holds /, the whole host,
// never less than the part it could have meant.
func HeldPath(p string) string {
	p = strings.TrimSpace(p)
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if c, err := CleanPath(p); err == nil {
		return c
	}
	i := strings.IndexFunc(p, func(r rune) bool {
		return strings.ContainsRune(pathMarks, r) || unicode.IsControl(r) || r == utf8.RuneError
	})
	if i < 0 {
		return ""
	}
	c, err := CleanPath(p[:strings.LastIndex(p[:i], "/")+1])
	if err != nil {
		return ""
	}
	return c
}
