package hostgrant_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

func TestSetText(t *testing.T) {
	line := hostgrant.Line
	want := hostgrant.Set{Lines: []string{line("w", "host:/b:/b"), line("w", "host:/a:/a:ro"), line("w", "device:/dev/x"), line("w", "host:/a:/a:ro"), line("w", "privileged")}}.Norm()
	if !slices.Equal(want.Lines, []string{"w device:/dev/x", "w host:/a:/a:ro", "w host:/b:/b", "w privileged"}) {
		t.Fatalf("norm = %v", want.Lines)
	}
	have := hostgrant.Set{Lines: []string{line("w", "host:/a:/a:ro")}}
	m := want.Missing(have)
	if !slices.Equal(m, []string{"w device:/dev/x", "w host:/b:/b", "w privileged"}) {
		t.Fatalf("missing = %v", m)
	}
	back, ok := hostgrant.Parse(hostgrant.Text(m))
	if !ok || !slices.Equal(back.Lines, m) {
		t.Fatalf("parse = %+v, %v", back, ok)
	}
	if _, ok := hostgrant.Parse("param x is not set"); ok {
		t.Fatal("parsed a foreign text")
	}
	// Dropping a line is not a difference that needs approval.
	if m := (hostgrant.Set{}).Missing(have); len(m) != 0 {
		t.Fatalf("subset asks for %v", m)
	}
	// Another tile's identical perm is not covered.
	if m := (hostgrant.Set{Lines: []string{line("b", "host:/a:/a:ro")}}).Missing(have); len(m) != 1 {
		t.Fatalf("tile b covered by tile a's line: %v", m)
	}
	sl, perm := hostgrant.Split(line("w", "lan:10.0.0.0/24:80"))
	if sl != "w" || perm != "lan:10.0.0.0/24:80" {
		t.Fatalf("split = %q %q", sl, perm)
	}
	if got := want.ForTile("w"); len(got.Lines) != 4 || len(want.ForTile("x").Lines) != 0 {
		t.Fatalf("for tile = %v", got.Lines)
	}
}

func TestApproveCheckRevoke(t *testing.T) {
	st := servicetest.Store(t)
	now := time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "A", Slug: "a", EnvColors: "{}", Settings: "{}", CreatedAt: now}))
	must(st.Stacks.Create(ctx, store.Stack{ID: "s1", OrgID: "o1", Name: "S", Slug: "s", Settings: "{}", CreatedAt: now}))
	must(st.Users.Create(ctx, store.User{ID: "u1", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	l := hostgrant.New(st.HostGrants)

	want := hostgrant.Set{Lines: []string{"w host:/var/run/docker.sock:/s"}}
	err := l.Check(ctx, "s1", want)
	if n, ok := errs.IsNeedsApproval(err); !ok || n.Stack != "s1" {
		t.Fatalf("check without a row = %v", err)
	}
	if err := l.Check(ctx, "s1", hostgrant.Set{}); err != nil {
		t.Fatalf("nothing asked: %v", err)
	}
	_, err = l.Approve(ctx, "s1", "u1", want)
	must(err)
	must(l.Check(ctx, "s1", want))
	// A second approval adds, it never drops what another env was granted.
	g, err := l.Approve(ctx, "s1", "u1", hostgrant.Set{Lines: []string{"x privileged"}})
	must(err)
	if g.Lines != "w host:/var/run/docker.sock:/s\nx privileged" {
		t.Fatalf("union = %+v", g)
	}
	// Revoking one tile leaves the other's lines.
	must(l.Revoke(ctx, "s1", "w"))
	if row, err := l.Row(ctx, "s1"); err != nil || row.Lines != "x privileged" {
		t.Fatalf("row after tile revoke = %+v, %v", row, err)
	}
	must(l.Revoke(ctx, "s1", "x"))
	if _, err := l.Row(ctx, "s1"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("row after last tile revoke = %v", err)
	}
	_, err = l.Approve(ctx, "s1", "u1", want)
	must(err)
	must(l.Revoke(ctx, "s1", ""))
	if _, err := l.Row(ctx, "s1"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("row after revoke = %v", err)
	}
	if _, ok := errs.IsNeedsApproval(l.Check(ctx, "s1", want)); !ok {
		t.Fatal("a revoked grant still passes")
	}
}

func TestSharePinnedLines(t *testing.T) {
	st := servicetest.Store(t)
	now := time.Now().UTC()
	for _, err := range []error{
		st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "A", Slug: "a", EnvColors: "{}", Settings: "{}", CreatedAt: now}),
		st.Stacks.Create(ctx, store.Stack{ID: "s", OrgID: "o1", Name: "S", Slug: "s", Settings: "{}", CreatedAt: now}),
		st.Users.Create(ctx, store.User{ID: "u", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	l := hostgrant.New(st.HostGrants)
	if _, err := l.Approve(ctx, "s", "u", hostgrant.Set{Lines: []string{"a share:m@10.0.0.5", "a share:m@10.0.0.6", "a share:mm@10.0.0.5", "b host:/x:/x"}}); err != nil {
		t.Fatal(err)
	}
	if m := (hostgrant.Set{Lines: []string{"a share:m"}}).Missing(hostgrant.Set{}); len(m) != 0 {
		t.Errorf("bare share marker is missing: %v", m)
	}
	if _, err := l.Retain(ctx, "s", "a", []string{"a share:m"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Of(ctx, "s"); len(got.Lines) != 3 {
		t.Errorf("retain kept %v", got.Lines)
	}
	if err := l.DropPerm(ctx, "s", "share:m"); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Of(ctx, "s"); len(got.Lines) != 1 || got.Has("a share:m@10.0.0.5") {
		t.Errorf("drop left %v", got.Lines)
	}
}

func TestParseFwd(t *testing.T) {
	for _, c := range []struct {
		perm string
		want hostgrant.Fwd
		ok   bool
	}{
		{"fwdauth:auth.lan@192.168.1.5:443", hostgrant.Fwd{Host: "auth.lan", Port: "443", IP: netip.MustParseAddr("192.168.1.5")}, true},
		{"fwdauth:auth@[fd00::5]:9091", hostgrant.Fwd{Host: "auth", Port: "9091", IP: netip.MustParseAddr("fd00::5")}, true},
		{"fwdauth:auth.lan@192.168.1.5", hostgrant.Fwd{}, false},
		{"fwdauth:@192.168.1.5:80", hostgrant.Fwd{}, false},
		{"fwdauth:auth.lan", hostgrant.Fwd{}, false},
		{"share:a@10.0.0.5:80", hostgrant.Fwd{}, false},
	} {
		got, ok := hostgrant.ParseFwd(c.perm)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: %+v %v, want %+v %v", c.perm, got, ok, c.want, c.ok)
		}
	}
}

// Approving a forward auth line drops older lines of the same slug, host and
// port only; other slugs, hosts and ports stay.
func TestApproveSupersedesFwd(t *testing.T) {
	st := servicetest.Store(t)
	now := time.Now().UTC()
	for _, err := range []error{
		st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "A", Slug: "a", EnvColors: "{}", Settings: "{}", CreatedAt: now}),
		st.Stacks.Create(ctx, store.Stack{ID: "s", OrgID: "o1", Name: "S", Slug: "s", Settings: "{}", CreatedAt: now}),
		st.Users.Create(ctx, store.User{ID: "u", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	l := hostgrant.New(st.HostGrants)
	old := []string{"a fwdauth:auth@10.0.0.5:443", "a fwdauth:auth@10.0.0.5:8443", "a fwdauth:other@10.0.0.5:443", "b fwdauth:auth@10.0.0.5:443", "a host:/x:/x"}
	if _, err := l.Approve(ctx, "s", "u", hostgrant.Set{Lines: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Approve(ctx, "s", "u", hostgrant.Set{Lines: []string{"a fwdauth:auth@10.0.0.6:443"}}); err != nil {
		t.Fatal(err)
	}
	got, _ := l.Of(ctx, "s")
	want := hostgrant.Set{Lines: []string{"a fwdauth:auth@10.0.0.6:443", "a fwdauth:auth@10.0.0.5:8443", "a fwdauth:other@10.0.0.5:443", "b fwdauth:auth@10.0.0.5:443", "a host:/x:/x"}}.Norm()
	if !slices.Equal(got.Lines, want.Lines) {
		t.Errorf("lines = %v, want %v", got.Lines, want.Lines)
	}
}

// One ask never stores two addresses of one tile, host and port; KeepFwd cuts
// the others on a fresh read and only when the kept line is there.
func TestApproveKeepsOneFwdAndKeepFwdCuts(t *testing.T) {
	st := servicetest.Store(t)
	now := time.Now().UTC()
	for _, err := range []error{
		st.Orgs.Create(ctx, store.Org{ID: "o1", Name: "A", Slug: "a", EnvColors: "{}", Settings: "{}", CreatedAt: now}),
		st.Stacks.Create(ctx, store.Stack{ID: "s", OrgID: "o1", Name: "S", Slug: "s", Settings: "{}", CreatedAt: now}),
		st.Users.Create(ctx, store.User{ID: "u", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	l := hostgrant.New(st.HostGrants)
	ask := hostgrant.Set{Lines: []string{"a fwdauth:auth@10.0.0.6:443", "a fwdauth:auth@10.0.0.5:443", "a fwdauth:auth@10.0.0.5:8443"}}
	if _, err := l.Approve(ctx, "s", "u", ask); err != nil {
		t.Fatal(err)
	}
	got, _ := l.Of(ctx, "s")
	if want := []string{"a fwdauth:auth@10.0.0.5:443", "a fwdauth:auth@10.0.0.5:8443"}; !slices.Equal(got.Lines, want) {
		t.Fatalf("lines = %v, want %v", got.Lines, want)
	}
	// old data with two lines
	row, _ := l.Row(ctx, "s")
	row.Lines += "\na fwdauth:auth@10.0.0.6:443\nb fwdauth:auth@10.0.0.6:443"
	if err := st.HostGrants.Update(ctx, row); err != nil {
		t.Fatal(err)
	}
	if cut, err := l.KeepFwd(ctx, "s", "a", "auth", "443", netip.MustParseAddr("10.0.0.9")); err != nil || len(cut) != 0 {
		t.Fatalf("a kept line that is not there cut %v %v", cut, err)
	}
	cut, err := l.KeepFwd(ctx, "s", "a", "auth", "443", netip.MustParseAddr("10.0.0.6"))
	if err != nil || !slices.Equal(cut, []string{"a fwdauth:auth@10.0.0.5:443"}) {
		t.Fatalf("cut = %v %v", cut, err)
	}
	got, _ = l.Of(ctx, "s")
	if want := []string{"a fwdauth:auth@10.0.0.5:8443", "a fwdauth:auth@10.0.0.6:443", "b fwdauth:auth@10.0.0.6:443"}; !slices.Equal(got.Lines, want) {
		t.Fatalf("lines after the cut = %v, want %v", got.Lines, want)
	}
}
