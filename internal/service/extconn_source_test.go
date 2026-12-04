package service

import "testing"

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
	} {
		if got := sourceOf(pinned, d, c.refs...); got != c.want {
			t.Errorf("%s: sourceOf = %q, want %q", name, got, c.want)
		}
	}
}
