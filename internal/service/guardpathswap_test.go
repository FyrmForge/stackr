package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// edgeZone is the DNS account of acme.dev. It offers a public edge ingress
// that needs a public address, the zone default of the cases.
type edgeZone struct{ *zoneFake }

func (edgeZone) Ingresses() []connectors.Ingress {
	return []connectors.Ingress{{Name: "edge", Label: "Edge", NeedsPublicIP: true, MaxDepth: 1}}
}

func (edgeZone) RecordOptions(string) map[string]string { return map[string]string{"proxied": "true"} }

func (edgeZone) Trusted(context.Context, string) ([]netip.Prefix, error) { return nil, nil }

// swapHost is the host every swap case moves its row on.
const swapHost = "app.acme.dev"

// swapRow is one domain row of a tile: its host, path and the ingress the
// stack file names ("" for none).
type swapRow struct{ host, path, ingress string }

// swapTile is a tile slug and its domain rows.
type swapTile struct {
	slug string
	rows []swapRow
}

// swapCase is a row change: stored holds the rows before, file the tiles the
// stack file names after. zone is the zone default ("" = direct).
type swapCase struct {
	zone    string
	stored  []swapTile
	file    []swapTile
	other   bool   // another stack of the org holds a private /c row on the host
	opens   bool   // the change opens the host, so the code gates it
	pr      bool   // the env is a PR env
	wantRow string // the stored line of the new /b row after a promote, "" = not checked
}

// swapTiles is the tiles block of a stack file: ts, each with its domain rows.
func swapTiles(ts ...swapTile) string {
	var y string
	for _, t := range ts {
		y += "    " + t.slug + ":\n      image: nginx:1\n      port: 80\n"
		if len(t.rows) > 0 {
			y += "      domains:\n"
		}
		for _, r := range t.rows {
			y += "        - host: " + r.host + "\n          path: " + r.path + "\n"
			if r.ingress != "" {
				y += "          tile_ingress: " + r.ingress + "\n"
			}
		}
	}
	return y
}

// swapYAML is a stack file whose base holds ts.
func swapYAML(ts ...swapTile) string {
	return "version: 1\nstack: shop\nladder: [dev]\nhead: main\nbase:\n  tiles:\n" + swapTiles(ts...)
}

// newSwapWorld is acme.dev managed with the case's zone default, a public
// controller, the tiles of stored promoted into dev and their rows stored.
func newSwapWorld(t *testing.T, c swapCase) *world {
	t.Helper()
	ctx := context.Background()
	w := newWorld(t, WithDNS(func(string, DNSCreds) (DNSProvider, error) { return edgeZone{&zoneFake{}}, nil }))
	w.fake.RunID = "c1"
	w.fake.Details = map[string]docker.Detail{"c1": {Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.5"}}}
	w.fake.Digests = map[string]string{"nginx:1": "sha256:n1"}
	ctl, err := w.st.Nodes.Get(ctx, storetest.Controller(t, w.st).ID)
	must(t, err)
	ctl.PublicIP = "198.51.100.1"
	must(t, w.st.Nodes.Update(ctx, ctl))
	srv, err := w.orch.AddConnector(ctx, ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"}})
	must(t, err)
	_, err = w.orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "acme.dev", nil)
	must(t, err)
	if c.zone != "" {
		_, err = w.orch.SetDNSDomainTileIngress(ctx, nil, srv.Connector.ID, "acme.dev", c.zone)
		must(t, err)
	}
	if c.pr {
		en, err := w.st.Environments.Get(ctx, w.env)
		must(t, err)
		en.Type = "ephemeral"
		must(t, w.st.Environments.Update(ctx, en))
	}
	var bare []swapTile
	for _, tl := range c.stored {
		bare = append(bare, swapTile{slug: tl.slug})
	}
	w.promoteTile(t, c.stored[0].slug, swapTiles(bare...))
	for _, tl := range c.stored {
		stored, err := w.orch.tiles.GetBySlug(ctx, w.env, tl.slug)
		must(t, err)
		for _, r := range tl.rows {
			must(t, w.st.Domains.Create(ctx, store.Domain{ID: uuid.NewString(), TileID: stored.ID, Host: r.host, Path: r.path, HTTPS: true, ProxyJSON: "{}", TileIngress: r.ingress, CreatedAt: time.Now()}))
		}
	}
	if c.other {
		addOtherStackRow(t, w)
	}
	return w
}

// addOtherStackRow stores a private /c row of swapHost on a tile of another
// stack of w's org.
func addOtherStackRow(t *testing.T, w *world) {
	t.Helper()
	ctx := context.Background()
	st, err := w.orch.CreateStack(ctx, w.org, "theirs", "")
	must(t, err)
	en, err := w.orch.CreateEnv(ctx, st.ID, "dev", EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	tl, err := w.orch.CreateTile(ctx, Tile{StackID: st.ID, EnvironmentID: en.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	must(t, w.st.Domains.Create(ctx, store.Domain{ID: uuid.NewString(), TileID: tl.ID, Host: swapHost, Path: "/c", HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
}

// swapRelease sets the stack file to ts and makes the release of it.
func swapRelease(t *testing.T, w *world, sha string, ts []swapTile) string {
	t.Helper()
	ctx := context.Background()
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	file := swapYAML(ts...)
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte(file), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test", []release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: sha}})
	must(t, err)
	return rel.ID
}

// privateOf is the wanted policy of host: true when it is private.
func privateOf(t *testing.T, w *world, host string) bool {
	t.Helper()
	p, err := w.orch.rawHostPlan(context.Background())
	must(t, err)
	h, ok := p.Hosts[host]
	if !ok {
		t.Fatalf("host %s not in the plan", host)
	}
	return h.Private
}

// storedOf is the stored rows of host as "tile path ingress" strings.
func storedOf(t *testing.T, w *world, host string) []string {
	t.Helper()
	ctx := context.Background()
	ds, err := w.st.Domains.List(ctx)
	must(t, err)
	var out []string
	for _, d := range ds {
		if canonHost(d.Host) != host {
			continue
		}
		tl, err := w.orch.tiles.Get(ctx, d.TileID)
		must(t, err)
		out = append(out, fmt.Sprintf("%s %s ingress=%q", tl.Slug, d.Path, d.TileIngress))
	}
	return out
}

// runSwap plans c, promotes it by hand with no code and, in a fresh world,
// automatically. An opening change is refused by hand, fails when automatic
// and only the promote with the code makes the host public. Any other change
// runs to done and keeps the host private.
func runSwap(t *testing.T, c swapCase) {
	t.Helper()
	ctx := context.Background()

	w := newSwapWorld(t, c)
	if !privateOf(t, w, swapHost) {
		t.Fatalf("setup: %s is not private before the change", swapHost)
	}
	rel := swapRelease(t, w, "c2", c.file)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel)
	must(t, err)
	pl := pp.Plan
	t.Logf("plan: opens=%v code=%q blockers=%v", pl.Opens, pl.OpensCode, pl.Blockers)
	switch {
	case c.opens && !slices.Equal(pl.Opens, []string{swapHost}):
		t.Fatalf("plan opens %v, want [%s]", pl.Opens, swapHost)
	case c.opens && pl.OpensCode == "":
		t.Fatal("plan opens a host but has no code")
	case !c.opens && len(pl.Opens) != 0:
		t.Fatalf("plan opens %v, want none", pl.Opens)
	}

	// by hand, no code
	var cn *ConfirmNeeded
	j, err := w.orch.Promote(ctx, nil, w.env, rel)
	switch {
	case c.opens:
		if !errors.As(err, &cn) {
			t.Fatalf("hand promote without the code: err = %v, want ConfirmNeeded", err)
		}
	case err != nil:
		t.Fatalf("hand promote: %v", err)
	default:
		if j = w.wait(t, j.ID); j.State != job.Done {
			t.Fatalf("hand promote: job %s %q", j.State, j.Error)
		}
	}
	if !privateOf(t, w, swapHost) {
		t.Errorf("hand promote without the code made %s public: stored=%v", swapHost, storedOf(t, w, swapHost))
	}
	if c.wantRow != "" && !slices.Contains(storedOf(t, w, swapHost), c.wantRow) {
		t.Errorf("stored rows %v, want %q", storedOf(t, w, swapHost), c.wantRow)
	}

	// automatic, in a fresh world
	w2 := newSwapWorld(t, c)
	rel2 := swapRelease(t, w2, "c2", c.file)
	aj, err := w2.orch.enqueuePromote(ctx, w2.env, rel2, true, false)
	must(t, err)
	aj = w2.wait(t, aj.ID)
	switch {
	case c.opens && aj.State != job.Failed:
		t.Errorf("automatic promote: job %s, want failed", aj.State)
	case !c.opens && aj.State != job.Done:
		t.Errorf("automatic promote: job %s %q, want done", aj.State, aj.Error)
	}
	if !privateOf(t, w2, swapHost) {
		t.Errorf("automatic promote without the code made %s public: stored=%v", swapHost, storedOf(t, w2, swapHost))
	}

	if c.opens {
		j, err := w.orch.PromoteTicked(ctx, nil, w.env, rel, nil, pl.OpensCode)
		must(t, err)
		if j = w.wait(t, j.ID); j.State != job.Done {
			t.Fatalf("promote with the code: job %s %q", j.State, j.Error)
		}
		if privateOf(t, w, swapHost) {
			t.Errorf("%s is still private after the promote with the code: stored=%v", swapHost, storedOf(t, w, swapHost))
		}
	}
}

// The zone default is public. A stack file that moves the only private row
// of a host to another path of that host must not open it without the code.
func TestPathSwapOneTile(t *testing.T) {
	t.Parallel()
	stored := []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}}
	file := []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", ""}}}}
	for _, zone := range []string{"edge", ""} {
		name := "zone default edge"
		if zone == "" {
			name = "zone default direct"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runSwap(t, swapCase{zone: zone, stored: stored, file: file, opens: true})
		})
	}
}

// The row sits on tile api and the file gives tile web the new path: api
// sorts first, so its removal is the one apply does before web's add.
func TestPathSwapAcrossTiles(t *testing.T) {
	t.Parallel()
	t.Run("losing tile sorts first", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			zone:   "edge",
			stored: []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/a", "tailscale"}}}, {slug: "web"}},
			file:   []swapTile{{slug: "api"}, {slug: "web", rows: []swapRow{{swapHost, "/b", ""}}}},
			opens:  true,
		})
	})
	t.Run("losing tile sorts last", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			zone:   "edge",
			stored: []swapTile{{slug: "api"}, {slug: "web", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
			file:   []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/b", ""}}}, {slug: "web"}},
			opens:  true,
		})
	})
}

// The host and path move from tile api to tile web unchanged: the file is
// blocked as already routed, and the host stays private.
func TestPathSwapTileMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := swapCase{
		zone:   "edge",
		stored: []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/a", "tailscale"}}}, {slug: "web"}},
		file:   []swapTile{{slug: "api"}, {slug: "web", rows: []swapRow{{swapHost, "/a", ""}}}},
	}
	w := newSwapWorld(t, c)
	rel := swapRelease(t, w, "c2", c.file)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel)
	must(t, err)
	if !strings.Contains(strings.Join(pp.Plan.Blockers, "\n"), "already routed to another tile") {
		t.Errorf("blockers = %v, want the path already routed", pp.Plan.Blockers)
	}
	if j, err := w.orch.Promote(ctx, nil, w.env, rel); err == nil {
		w.wait(t, j.ID)
	}
	if !privateOf(t, w, swapHost) {
		t.Errorf("blocked file made %s public", swapHost)
	}
}

// Another private row of the host stays on a tile of another stack: nothing
// may open, the promote runs to done and the new row joins the private name.
func TestPathSwapGuardKeepsPrivate(t *testing.T) {
	t.Parallel()
	runSwap(t, swapCase{
		zone:    "edge",
		stored:  []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
		file:    []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", ""}}}},
		other:   true,
		wantRow: `mon /b ingress="tailscale"`,
	})
}

// A PR env cannot change who can reach a host, so the swap is blocked.
func TestPathSwapPREnvIsBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := swapCase{
		zone:   "edge",
		pr:     true,
		stored: []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
		file:   []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", ""}}}},
	}
	w := newSwapWorld(t, c)
	rel := swapRelease(t, w, "c2", c.file)
	pp, err := w.orch.PlanPromote(ctx, nil, w.env, rel)
	must(t, err)
	if !strings.Contains(strings.Join(pp.Plan.Blockers, "\n"), "cannot change who can reach") {
		t.Errorf("blockers = %v, want the PR env refused", pp.Plan.Blockers)
	}
}
