package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// An env rename that moves its generated hosts asks for them before it
// commits, under their new names: a refused rename leaves the env alone, and
// the code covers the move, so no second question comes after the rename is
// in.
func TestEnvRenameAsksForItsAutoHostsBeforeCommitting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	_, err = z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", true, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	row, err := z.env.Store.Domains.Get(ctx, auto.ID)
	must(t, err)
	row.TileIngress = "direct" // its own pick: the move writes it to the rows of the new name
	must(t, z.env.Store.Domains.Update(ctx, row))
	en, err := z.env.Store.Environments.Get(ctx, z.tile.Env)
	must(t, err)
	next := strings.Replace(auto.Host, "."+en.Slug+".", ".qb.", 1)
	if next == auto.Host {
		t.Fatalf("setup: %s has no env label", auto.Host)
	}
	must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "sitter", TileID: z.tile.ID, Host: next, Path: "/s", HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	_, _, _, err = z.env.Orch.RenameEnvMove(ctx, nil, z.tile.Env, "qb", "")
	var cn *service.ConfirmNeeded
	if !errors.As(err, &cn) || !strings.Contains(strings.Join(cn.Lines(), "\n"), next) {
		t.Fatalf("err = %v, want the list naming %s", err, next)
	}
	if now, _ := z.env.Store.Environments.Get(ctx, z.tile.Env); now.Slug != en.Slug {
		t.Fatalf("the refused rename went in: env is %s", now.Slug)
	}
	if _, _, _, err = z.env.Orch.RenameEnvMove(ctx, nil, z.tile.Env, "qb", cn.Code); err != nil {
		t.Fatalf("with the code: %v", err)
	}
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || got.Host != next {
		t.Errorf("row %+v %v, want it on %s", got, err, next)
	}
}

// A tile rename moves its generated host; a row that names no ingress joins
// the rows already on the new name. Where that would change who can reach an
// address nobody can be asked (the rename is in), so the row stays on its old
// name and the rename says so.
func TestAutoHostMoveOntoADirectHostIsHeldBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	_, err = z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", false, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	if !z.private(t, auto.Host) {
		t.Fatalf("setup: %s is not private", auto.Host)
	}
	tl, err := z.env.Store.Tiles.Get(ctx, z.tile.ID)
	must(t, err)
	next := strings.Replace(auto.Host, tl.Slug+".", "renamed.", 1)
	if next == auto.Host {
		t.Fatalf("setup: %s does not hold the tile slug %s", auto.Host, tl.Slug)
	}
	must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "sitter", TileID: z.tile.ID, Host: next, Path: "/s", HTTPS: true, ProxyJSON: "{}", TileIngress: "direct", CreatedAt: time.Now()}))
	_, warn, err := z.env.Orch.RenameTile(ctx, z.tile.ID, "renamed")
	must(t, err)
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || got.Host != auto.Host {
		t.Errorf("row %+v %v, want it still on %s", got, err, auto.Host)
	}
	if !strings.Contains(strings.Join(warn, "\n"), auto.Host+" stays on its old name") {
		t.Errorf("warn = %v, want the held row named", warn)
	}
	if !z.private(t, auto.Host) {
		t.Error("the held row's address is no longer private")
	}
}

// A rename whose generated host lands on an address another row holds is
// refused before the slug commits: nothing of the env changes, so the old
// name is not left behind under a new default.
func TestEnvRenameOntoATakenAutoHostIsRefusedBeforeItCommits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	_, err = z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", true, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	en, err := z.env.Store.Environments.Get(ctx, z.tile.Env)
	must(t, err)
	next := strings.Replace(auto.Host, "."+en.Slug+".", ".qb.", 1)
	if next == auto.Host {
		t.Fatalf("setup: %s has no env label", auto.Host)
	}
	row, err := z.env.Store.Domains.Get(ctx, auto.ID)
	must(t, err)
	must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "taker", TileID: z.tile.ID, Host: next, Path: row.Path, HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	if _, _, _, err = z.env.Orch.RenameEnvMove(ctx, nil, z.tile.Env, "qb", ""); err == nil {
		t.Fatal("the rename onto a taken address went in")
	}
	if now, _ := z.env.Store.Environments.Get(ctx, z.tile.Env); now.Slug != en.Slug {
		t.Errorf("the refused rename committed: env is %s", now.Slug)
	}
}

// A generated host that cannot move (its new address is taken) stays where it
// is with a line saying so; the others still move, and the rename is no error.
func TestAutoHostRefusalHoldsOnlyThatRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	_, err = z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", false, "")
	must(t, err)
	first, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true, Path: "/one"})
	must(t, err)
	second, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true, Path: "/two"})
	must(t, err)
	tl, err := z.env.Store.Tiles.Get(ctx, z.tile.ID)
	must(t, err)
	next := strings.Replace(first.Host, tl.Slug+".", "renamed.", 1)
	if next == first.Host {
		t.Fatalf("setup: %s does not hold the tile slug", first.Host)
	}
	must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "taker", TileID: z.tile.ID, Host: next, Path: "/one", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	_, warn, err := z.env.Orch.RenameTile(ctx, z.tile.ID, "renamed")
	must(t, err)
	if got, _ := z.env.Store.Domains.Get(ctx, first.ID); got.Host != first.Host {
		t.Errorf("the refused row moved to %s", got.Host)
	}
	if got, _ := z.env.Store.Domains.Get(ctx, second.ID); got.Host != next {
		t.Errorf("the other row is on %s, want %s", got.Host, next)
	}
	if !strings.Contains(strings.Join(warn, "\n"), first.Host+" stays on its old name") {
		t.Errorf("warn = %v", warn)
	}
}

// A domain resource rename writes its rows in one transaction: a row that
// lands on a host another org also holds joins only the rows of its own org,
// as the guard's simulation assumes, and leaves the other org's pick alone.
func TestResourceRenameLeavesAnotherOrgsRowsOnTheNewHostAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	res, err := z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", false, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	row, err := z.env.Store.Domains.Get(ctx, auto.ID)
	must(t, err)
	row.TileIngress = "direct"
	must(t, z.env.Store.Domains.Update(ctx, row))
	theirs := z.env.Tile(t, z.other)
	next := strings.Replace(auto.Host, "sub.acme.dev", "sub2.acme.dev", 1)
	must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "theirs", TileID: theirs.ID, Host: next, Path: "/x", HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
	if _, err := z.env.Orch.RenameDomainResource(ctx, res.ID, "sub2.acme.dev"); err != nil {
		var cn *service.ConfirmNeeded
		if !errors.As(err, &cn) {
			t.Fatal(err)
		}
		if _, err := z.env.Orch.RenameDomainResource(ctx, res.ID, "sub2.acme.dev", cn.Code); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || got.Host != next {
		t.Fatalf("row %+v %v, want it on %s", got, err, next)
	}
	if got, _ := z.env.Store.Domains.Get(ctx, "theirs"); got.TileIngress != "tailscale" {
		t.Errorf("the other org's row on %s was written to %q", next, got.TileIngress)
	}
}

// Two generated rows whose new names would be the same address stop the
// rename before anything is written: the env keeps its slug and both rows
// keep their names, so no row is left under the new tier's default.
func TestEnvRenameWithTwoRowsOntoOneAddressWritesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	_, err = z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", true, "")
	must(t, err)
	first, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true, Path: "/app"})
	must(t, err)
	_, err = z.env.Orch.CreateDomainResource(ctx, "stack", st.ID, "stk.acme.dev", true, "")
	must(t, err)
	second, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true, Path: "/app"})
	if err != nil {
		t.Skipf("setup: %v", err)
	}
	if first.Host == second.Host {
		t.Skip("setup: both rows on one host")
	}
	en, err := z.env.Store.Environments.Get(ctx, z.tile.Env)
	must(t, err)
	if _, _, _, err = z.env.Orch.RenameEnvMove(ctx, nil, z.tile.Env, "qb", ""); err == nil {
		t.Fatal("the rename went in")
	}
	if now, _ := z.env.Store.Environments.Get(ctx, z.tile.Env); now.Slug != en.Slug {
		t.Errorf("env is %s", now.Slug)
	}
	for _, d := range []service.Domain{first, second} {
		if got, _ := z.env.Store.Domains.Get(ctx, d.ID); got.Host != d.Host {
			t.Errorf("row moved to %s", got.Host)
		}
	}
}
