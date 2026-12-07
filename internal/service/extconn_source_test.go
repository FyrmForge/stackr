package service

import (
	"strings"
	"testing"
)

func TestSourceOfKeepsOnlyTheSameRepository(t *testing.T) {
	const d = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pinned := "ghcr.io/acme/dns@" + d
	for name, c := range map[string]struct {
		refs []string
		want string
	}{
		"typed tag":          {[]string{"ghcr.io/acme/dns:1", pinned}, "ghcr.io/acme/dns:1"},
		"only the pinned":    {[]string{"", pinned}, pinned},
		"another repository": {[]string{"ghcr.io/evil/dns:1"}, ""},
		"a login":            {[]string{"me:secret@ghcr.io/acme/dns:1"}, ""},
		"free text":          {[]string{"hello there"}, ""},
		"text after at":      {[]string{"ghcr.io/acme/dns@hello\x1b[2J"}, ""},
		"another digest":     {[]string{"ghcr.io/acme/dns@sha256:" + strings.Repeat("b", 64)}, ""},
		"the pinned digest":  {[]string{"ghcr.io/acme/dns:1@" + d}, "ghcr.io/acme/dns:1@" + d},
		"odd tag":            {[]string{"ghcr.io/acme/dns:1 2"}, ""},
		"tag with escape":    {[]string{"ghcr.io/acme/dns:1\x1b"}, ""},
		"long tag":           {[]string{"ghcr.io/acme/dns:" + strings.Repeat("a", 129)}, ""},
		"over 300":           {[]string{"ghcr.io/acme/dns@" + strings.Repeat("a", 400)}, ""},
	} {
		if got := sourceOf(pinned, d, c.refs...); got != c.want {
			t.Errorf("%s: sourceOf = %q, want %q", name, got, c.want)
		}
	}
}
