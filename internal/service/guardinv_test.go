package service

import (
	"context"
	"testing"
)

// A broken connection of one org makes that org's inventory incomplete and
// nobody else's; a host nobody can place stays unknown to the server-wide
// reader (B7). The host is never listed as public.
func TestInventoryCompletenessIsPerOrg(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	plan := HostPlan{Complete: false, Unknown: map[string]string{"x.a.dev": "org-a", "y.dev": ""}, Hosts: map[string]HostPolicy{}}
	a, b := "org-a", "org-b"
	for _, tc := range []struct {
		name     string
		org      *string
		complete bool
	}{
		{"owner org", &a, false},
		{"other org, an unplaced host could be anyone's", &b, false},
		{"server wide", nil, false},
	} {
		inv, err := w.orch.addressesOf(ctx, tc.org, plan, nil)
		if err != nil {
			t.Fatal(err)
		}
		if inv.Complete != tc.complete {
			t.Errorf("%s: complete = %v, want %v", tc.name, inv.Complete, tc.complete)
		}
	}
	plan.Unknown = map[string]string{"x.a.dev": "org-a"}
	inv, err := w.orch.addressesOf(ctx, &b, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !inv.Complete || len(inv.Unknown) != 0 {
		t.Errorf("org-b with only org-a's host unknown: complete %v unknown %v", inv.Complete, inv.Unknown)
	}
	if inv, err = w.orch.addressesOf(ctx, &a, plan, nil); err != nil || inv.Complete || len(inv.Unknown) != 1 {
		t.Errorf("org-a: complete %v unknown %v err %v", inv.Complete, inv.Unknown, err)
	}
}

// A change refuses over a host it could not resolve only when the host may be
// one it changes: its org, an unknown org, a server wide change, or a row it
// names.
func TestChangeTouchesOnlyItsOwnUnknownHosts(t *testing.T) {
	t.Parallel()
	mine := hostChange{OrgID: "a", Rows: []hostRow{{Host: "named.dev"}}}
	for _, tc := range []struct {
		host, org string
		c         hostChange
		want      bool
	}{
		{"h.dev", "a", mine, true},
		{"h.dev", "b", mine, false},
		{"h.dev", "", mine, true},
		{"named.dev", "b", mine, true},
		{"h.dev", "b", hostChange{}, true},
	} {
		if got := tc.c.touches(tc.host, tc.org); got != tc.want {
			t.Errorf("touches(%s, org %q) = %v, want %v", tc.host, tc.org, got, tc.want)
		}
	}
}
