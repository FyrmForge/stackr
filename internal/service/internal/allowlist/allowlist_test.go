package allowlist_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/allowlist"
)

func TestParse(t *testing.T) {
	many := make([]string, allowlist.MaxEntries+1)
	for i := range many {
		many[i] = "10.0.0.1"
	}
	tests := []struct {
		name    string
		in      []string
		anyone  bool
		n, refs int
		err     string
	}{
		{"v4", []string{"10.0.0.1"}, false, 1, 0, ""},
		{"v6", []string{"2001:db8::1"}, false, 1, 0, ""},
		{"ranges", []string{"10.0.0.0/8", "2001:db8::/32"}, false, 2, 0, ""},
		{"anyone", []string{"anyone"}, true, 0, 0, ""},
		{"anyone mixed", []string{"anyone", "10.0.0.1"}, false, 0, 0, "stands alone"},
		{"empty", nil, false, 0, 0, "at least one"},
		{"ref", []string{"${{ params.net.office }}", "10.0.0.1"}, false, 1, 1, ""},
		{"half ref", []string{"10.${{ params.net.o }}"}, false, 0, 0, "whole entry"},
		{"junk", []string{"nope"}, false, 0, 0, "not an address"},
		{"bad range", []string{"10.0.0.1/40"}, false, 0, 0, "not an address"},
		{"too many", many, false, 0, 0, "at most"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, ps, refs, err := allowlist.Parse(tc.in)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || a != tc.anyone || len(ps) != tc.n || len(refs) != tc.refs {
				t.Fatalf("got %v %v %v %v", a, ps, refs, err)
			}
		})
	}
}

func TestParseMasksRange(t *testing.T) {
	_, ps, _, err := allowlist.Parse([]string{"10.0.0.5/24"})
	if err != nil || len(ps) != 1 || ps[0].String() != "10.0.0.0/24" {
		t.Fatalf("got %v %v", ps, err)
	}
}

func TestResolve(t *testing.T) {
	vals := map[string]string{"a": "10.0.0.1, 192.168.0.0/16", "b": "2001:db8::1", "e": "", "x": "10.0.0.1,,10.0.0.2", "j": "nope"}
	expand := func(r string) (string, error) {
		v, ok := vals[r]
		if !ok {
			return "", fmt.Errorf("%s unset", r)
		}
		return v, nil
	}
	ps, err := allowlist.Resolve([]string{"a", "b"}, expand)
	if err != nil || len(ps) != 3 || ps[0].String() != "10.0.0.1/32" || ps[2].String() != "2001:db8::1/128" {
		t.Fatalf("got %v %v", ps, err)
	}
	for r, want := range map[string]string{"e": "resolves to nothing", "x": "empty entry", "j": "not an address", "zz": "unset"} {
		if _, err := allowlist.Resolve([]string{r}, expand); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", r, err, want)
		}
	}
}
