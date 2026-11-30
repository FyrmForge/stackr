package service

import "testing"

func TestRefuseServerRefsEntrypoint(t *testing.T) {
	for in, bad := range map[string]bool{
		"sh -c":       false,
		"":            false,
		"sh ${{ x }}": true,
		`sh "open`:    true,
	} {
		err := refuseServerRefs(Tile{Entrypoint: in})
		if (err != nil) != bad {
			t.Errorf("entrypoint %q: err = %v, want refusal %v", in, err, bad)
		}
	}
}

func TestRefuseControlChars(t *testing.T) {
	for _, c := range []struct {
		cmd, ep string
		bad     bool
	}{
		{"run --a", "sh -c", false},
		{"echo a\n\tb\r\n", "", false},
		{"a\x00b", "", true},
		{"a", "b\x00", true},
		{"a\x1bb", "", true},
		{"a\x7f", "", true},
	} {
		err := refuseControlChars(Tile{Command: c.cmd, Entrypoint: c.ep})
		if (err != nil) != c.bad {
			t.Errorf("command %q entrypoint %q: err = %v, want refusal %v", c.cmd, c.ep, err, c.bad)
		}
	}
}
