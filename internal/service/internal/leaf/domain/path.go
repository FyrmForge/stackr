package domain

import (
	"path"
	"strings"
	"unicode"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// pathMarks are the characters Caddy's path matcher or a URL gives a meaning
// of their own; a row's path may hold none of them.
const pathMarks = " *?#[]\\%{}"

// CleanPath is the one form of a row's path: "" for the whole host, else
// /a/b with no trailing slash, doubled slash or dot segment. Caddy compares
// a path as written, so /admin/ would leave /admin and /admin/x open. What
// cannot be cleaned (a mark Caddy reads as a pattern, a control character) is
// an error. Case is kept; PathKey compares it away.
func CleanPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "", nil
	}
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, pathMarks) || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return "", errs.Invalidf("path", "a path starts with / and has no spaces or marks like * ? # [ ] \\ %% { }")
	}
	if c := path.Clean(p); c != "/" {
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
	i := strings.IndexFunc(p, func(r rune) bool { return strings.ContainsRune(pathMarks, r) || unicode.IsControl(r) })
	if i < 0 {
		return ""
	}
	c, err := CleanPath(p[:strings.LastIndex(p[:i], "/")+1])
	if err != nil {
		return ""
	}
	return c
}
