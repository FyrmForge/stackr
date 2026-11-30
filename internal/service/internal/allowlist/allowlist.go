// Package allowlist parses address lists: who may reach a published port or a
// domain. One parser for the tile leaf and the domain leaf.
package allowlist

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

// Anyone is the one word that means no restriction.
const Anyone = "anyone"

// MaxEntries caps a list: the rules are written per entry.
const MaxEntries = 256

// Parse reads entries as written. It returns anyone=true for the word alone,
// otherwise the addresses and ranges. An entry that is one whole ${{ }} ref is
// not parsed here: it is returned in refs, in order, for Resolve at build time.
// Empty lists, anyone beside other entries, half refs and too many entries are
// errors.
func Parse(entries []string) (anyone bool, prefixes []netip.Prefix, refs []string, err error) {
	if len(entries) == 0 {
		return false, nil, nil, fmt.Errorf("an allow list needs at least one entry; write %q to allow everyone", Anyone)
	}
	if len(entries) > MaxEntries {
		return false, nil, nil, fmt.Errorf("an allow list holds at most %d entries, got %d", MaxEntries, len(entries))
	}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		switch {
		case e == Anyone:
			if len(entries) > 1 {
				return false, nil, nil, fmt.Errorf("%q stands alone; remove the other entries", Anyone)
			}
			return true, nil, nil, nil
		case planfile.IsRef(e):
			refs = append(refs, e)
		case strings.Contains(e, "${{") || strings.Contains(e, "}}"):
			return false, nil, nil, fmt.Errorf("%q: a param ref is a whole entry, never part of one", e)
		default:
			p, err := parseAddr(e)
			if err != nil {
				return false, nil, nil, err
			}
			prefixes = append(prefixes, p)
		}
	}
	return false, prefixes, refs, nil
}

// Resolve is the build-time step: each ref is expanded by expand, its value
// split on commas, and every part parsed. A part that is empty, or a ref that
// resolves to nothing, is an error.
func Resolve(refs []string, expand func(string) (string, error)) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, r := range refs {
		v, err := expand(r)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("%s resolves to nothing", r)
		}
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, fmt.Errorf("%s: an empty entry in %q", r, v)
			}
			p, err := parseAddr(part)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", r, err)
			}
			out = append(out, p)
		}
	}
	if len(out) > MaxEntries {
		return nil, fmt.Errorf("an allow list holds at most %d entries, got %d", MaxEntries, len(out))
	}
	return out, nil
}

// parseAddr takes an address or a CIDR range; an address becomes /32 or /128.
func parseAddr(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%q is not an address or range", s)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("%q is not an address or range", s)
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}
