package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A row that moves to another host keeps its own pick and writes it to the
// rows already there: moving a direct row onto a private address opens it,
// moving a tailscale row onto a public one closes it. The guard asks either
// way, whichever row's id sorts first.
func TestRowMovedOntoAnotherHostAsks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		moverPick    string // the moving row's own pick
		sitterPick   string // the row already on the target host
		moverID, sID string
		opens        bool
	}{
		{"opens, mover first", "direct", "tailscale", "aaa-mover", "zzz-sitter", true},
		{"opens, sitter first", "direct", "tailscale", "zzz-mover", "aaa-sitter", true},
		{"closes, mover first", "tailscale", "direct", "aaa-mover", "zzz-sitter", false},
		{"closes, sitter first", "tailscale", "direct", "zzz-mover", "aaa-sitter", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newCutRig(t)
			mk := func(id, host, pick string, tile string) {
				must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: id, TileID: tile, Host: host, Path: "/" + id, HTTPS: true, ProxyJSON: "{}", TileIngress: pick, CreatedAt: time.Now()}))
			}
			mk(tc.sID, "app.acme.dev", tc.sitterPick, r.prod.ID)
			mk(tc.moverID, "api.acme.dev", tc.moverPick, r.dev.ID)
			if r.want(t, "app.acme.dev").Private != tc.opens {
				t.Fatal("setup: the target host is not what the case says")
			}
			_, err := r.env.Orch.UpdateDomain(ctx, tc.moverID, service.DomainSpec{Host: "app.acme.dev", Port: 80, Path: "/" + tc.moverID, TileIngress: tc.moverPick})
			var cn *service.ConfirmNeeded
			if !errors.As(err, &cn) {
				t.Fatalf("err = %v, want the list", err)
			}
			if len(cn.Flips) == 0 || cn.Flips[0].Host != "app.acme.dev" {
				t.Errorf("flips = %+v, want app.acme.dev named", cn.Flips)
			}
			if r.want(t, "app.acme.dev").Private != tc.opens {
				t.Error("a refused move changed the host")
			}
			_, err = r.env.Orch.UpdateDomain(ctx, tc.moverID, service.DomainSpec{Host: "app.acme.dev", Port: 80, Path: "/" + tc.moverID, TileIngress: tc.moverPick, Confirm: cn.Code})
			must(t, err)
			if r.want(t, "app.acme.dev").Private != !tc.opens {
				t.Error("with the code the move did not land")
			}
		})
	}
}

// The guard's picture of a row that moves to another host is the write's: the
// same rows end on the same picks, in both directions, for every way the
// moving row can name its ingress, whichever ids sort first.
func TestMovedRowSimulationMatchesTheWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	type pair struct{ sitter, mover string }
	for _, ids := range [][2]string{{"aaa", "zzz"}, {"zzz", "aaa"}} {
		for _, p := range []pair{{"tailscale", "direct"}, {"direct", "tailscale"}, {"direct", "direct"}} {
			for _, named := range []string{p.mover, "", p.sitter} {
				t.Run(ids[0]+"-"+p.sitter+"-"+p.mover+"-as-"+named, func(t *testing.T) {
					t.Parallel()
					r := newCutRig(t)
					rows := map[string]string{"s1": ids[0] + "-1", "s2": ids[0] + "-2", "m": ids[1] + "-m"}
					mk := func(id, host, pick, tile string) {
						must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: id, TileID: tile, Host: host, Path: "/" + id, HTTPS: true, ProxyJSON: "{}", TileIngress: pick, CreatedAt: time.Now()}))
					}
					mk(rows["s1"], "app.acme.dev", p.sitter, r.prod.ID)
					mk(rows["s2"], "app.acme.dev", p.sitter, r.prod.ID)
					mk(rows["m"], "api.acme.dev", p.mover, r.dev.ID)
					sim, err := r.env.Orch.SimulateRowsForTest(ctx, service.HostChange{OrgID: r.org, Rows: []service.HostRow{{ID: rows["m"], Host: "app.acme.dev", Explicit: named}}})
					must(t, err)
					spec := service.DomainSpec{Host: "app.acme.dev", Port: 80, Path: "/" + rows["m"], TileIngress: named}
					_, err = r.env.Orch.UpdateDomain(ctx, rows["m"], spec)
					var cn *service.ConfirmNeeded
					if errors.As(err, &cn) {
						spec.Confirm = cn.Code
						_, err = r.env.Orch.UpdateDomain(ctx, rows["m"], spec)
					}
					must(t, err)
					for _, id := range rows {
						got, err := r.env.Store.Domains.Get(ctx, id)
						must(t, err)
						if sim[id] != got.TileIngress {
							t.Errorf("row %s: the guard saw %q, the write left %q", id, sim[id], got.TileIngress)
						}
					}
				})
			}
		}
	}
}

// The provider is asked about a new name without the ingress lock: while it
// answers, another ingress verb still runs.
func TestRenameAskedOfTheProviderDoesNotHoldTheIngressLock(t *testing.T) {
	t.Parallel()
	z := newZoneRig(t)
	ctx := context.Background()
	ds, err := z.env.Store.Domains.ListByTile(ctx, z.tile.ID)
	must(t, err)
	other, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Host: "second.acme.dev", Path: "/two", Port: 80})
	must(t, err)
	free := make(chan error, 1)
	z.env.DNS.AfterNextGet(func() {
		go func() {
			_, err := z.env.Orch.UpdateDomain(ctx, other.ID, service.DomainSpec{Host: "second.acme.dev", Path: "/two", Port: 80, TileIngress: "tailscale"})
			free <- err
		}()
		select {
		case err := <-free:
			t.Log("the other verb finished:", err)
		case <-time.After(3 * time.Second):
			t.Error("another ingress verb waited for the provider's answer")
		}
	})
	_, err = z.env.Orch.UpdateDomain(ctx, ds[0].ID, service.DomainSpec{Host: "third.acme.dev", Path: "/", Port: 80})
	must(t, err)
}

// Who else holds a host is read under the ingress lock, after the provider
// answered: an org that takes the name while the provider is asked wins, and
// the edit that was already past its first check is refused.
func TestHostOwnershipIsCheckedAgainUnderTheLock(t *testing.T) {
	t.Parallel()
	z := newZoneRig(t)
	ctx := context.Background()
	ds, err := z.env.Store.Domains.ListByTile(ctx, z.tile.ID)
	must(t, err)
	theirs := z.env.Tile(t, z.other)
	z.env.DNS.AfterNextGet(func() {
		must(t, z.env.Store.Domains.Create(ctx, store.Domain{ID: "theirs", TileID: theirs.ID, Host: "third.acme.dev", Path: "/login", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	})
	if _, err = z.env.Orch.UpdateDomain(ctx, ds[0].ID, service.DomainSpec{Host: "third.acme.dev", Path: "/", Port: 80}); err == nil {
		t.Fatal("the edit took a host another org took while the provider was asked")
	}
	if got, _ := z.env.Store.Domains.Get(ctx, ds[0].ID); got.Host != "shop.acme.dev" {
		t.Errorf("row is on %s", got.Host)
	}
}
