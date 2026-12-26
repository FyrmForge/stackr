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

// swapHost is the host every swap case moves its rows on.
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
	zone      string
	stored    []swapTile
	file      []swapTile
	public    bool     // the host is public before the change
	opens     bool     // the change opens the host, so the code gates it
	warn      bool     // the plan warns once that a kept private row stays private
	warnFirst bool     // the first plan of runRepeat warns so
	other     bool     // another stack of the org holds a private /c row on the host
	pr        bool     // the env is a PR env
	wantRow   string   // the stored line of the new row after a promote
	gone      []string // stored lines that must be gone after a promote
	also      []string // stored lines that must stay after a promote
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

// planOf plans rel in w's env.
func planOf(t *testing.T, w *world, rel string) *Plan {
	t.Helper()
	pp, err := w.orch.PlanPromote(context.Background(), nil, w.env, rel)
	must(t, err)
	return pp.Plan
}

// checkPlan asserts the plan of c: the opens, no blockers, and the warning
// about the kept private row once when c warns.
func checkPlan(t *testing.T, pl *Plan, c swapCase) {
	t.Helper()
	var want []string
	if c.opens {
		want = []string{swapHost}
	}
	if !slices.Equal(pl.Opens, want) {
		t.Errorf("plan opens %v, want %v", pl.Opens, want)
	}
	if c.opens && pl.OpensCode == "" {
		t.Error("plan opens a host but has no code")
	}
	if len(pl.Blockers) != 0 {
		t.Errorf("plan blocked: %v", pl.Blockers)
	}
	n := 0
	for _, w := range pl.Warnings {
		if strings.HasPrefix(w, swapHost+" stays private") {
			n++
		}
	}
	if wantN := map[bool]int{true: 1, false: 0}[c.warn]; n != wantN {
		t.Errorf("warnings %v: %d about %s, want %d", pl.Warnings, n, swapHost, wantN)
	}
}

// checkStored asserts the rows of c after a promote: the new row, the gone
// rows removed and the rows that stay.
func checkStored(t *testing.T, w *world, c swapCase) {
	t.Helper()
	stored := storedOf(t, w, swapHost)
	if c.wantRow != "" && !slices.Contains(stored, c.wantRow) {
		t.Errorf("stored %v, want %q", stored, c.wantRow)
	}
	for _, g := range c.gone {
		if slices.Contains(stored, g) {
			t.Errorf("stored %v, want %q gone", stored, g)
		}
	}
	for _, a := range c.also {
		if !slices.Contains(storedOf(t, w, swapHost), a) {
			t.Errorf("stored %v, want %q to stay", storedOf(t, w, swapHost), a)
		}
	}
}

// runSwap plans c, promotes it by hand with no code and, in a fresh world,
// automatically. An opening change is refused by hand, fails when automatic
// and only the promote with the code makes the host public. Any other change
// runs to done and the host stays private.
func runSwap(t *testing.T, c swapCase) {
	t.Helper()
	ctx := context.Background()

	w := newSwapWorld(t, c)
	if priv := privateOf(t, w, swapHost); priv == c.public {
		t.Fatalf("setup: %s private=%v before the change", swapHost, priv)
	}
	rel := swapRelease(t, w, "c2", c.file)
	pl := planOf(t, w, rel)
	checkPlan(t, pl, c)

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
	if !c.opens {
		checkStored(t, w, c)
	}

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

// runRepeat promotes the file of c twice, by hand in one world and
// automatically in another. The second plan has no changes and asks nothing,
// both promotes end done and the host stays private.
func runRepeat(t *testing.T, c swapCase) {
	t.Helper()
	ctx := context.Background()

	w := newSwapWorld(t, c)
	rel := swapRelease(t, w, "c2", c.file)
	first := c
	first.warn = c.warnFirst
	checkPlan(t, planOf(t, w, rel), first)
	j, err := w.orch.Promote(ctx, nil, w.env, rel)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("first promote: job %s %q", j.State, j.Error)
	}
	checkStored(t, w, c)

	rel2 := swapRelease(t, w, "c3", c.file)
	pl := planOf(t, w, rel2)
	checkPlan(t, pl, c)
	if len(pl.Changes) != 0 {
		t.Errorf("second plan has %d changes, want none", len(pl.Changes))
	}
	j, err = w.orch.Promote(ctx, nil, w.env, rel2)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Errorf("second promote by hand: job %s %q", j.State, j.Error)
	}
	if !privateOf(t, w, swapHost) {
		t.Errorf("second promote by hand made %s public: stored=%v", swapHost, storedOf(t, w, swapHost))
	}

	w2 := newSwapWorld(t, c)
	for i, sha := range []string{"c2", "c3"} {
		r := swapRelease(t, w2, sha, c.file)
		aj, err := w2.orch.enqueuePromote(ctx, w2.env, r, true, false)
		must(t, err)
		if aj = w2.wait(t, aj.ID); aj.State != job.Done {
			t.Errorf("automatic promote %d: job %s %q", i+1, aj.State, aj.Error)
		}
	}
	if !privateOf(t, w2, swapHost) {
		t.Errorf("automatic promotes made %s public: stored=%v", swapHost, storedOf(t, w2, swapHost))
	}
	checkStored(t, w2, c)
}

// failWrite makes every write of table that event and when match fail, until
// the returned func drops the trigger that does it.
func failWrite(t *testing.T, w *world, table, event, when string) func() {
	t.Helper()
	ctx := context.Background()
	_, err := w.st.DB().ExecContext(ctx, fmt.Sprintf("CREATE TRIGGER swap_fail BEFORE %s ON %s WHEN %s BEGIN SELECT RAISE(ABORT, 'injected write failure'); END", event, table, when))
	must(t, err)
	return func() {
		_, err := w.st.DB().ExecContext(ctx, "DROP TRIGGER swap_fail")
		must(t, err)
	}
}

// runStop promotes c by hand while the first write matching when fails. The
// job fails, the rows of c's stored state that the failure kept are still
// there and the host stays private. The next plan asks nothing, and the
// rerun by hand ends done with the rows of c gone.
func runStop(t *testing.T, c swapCase, table, event, when string) {
	t.Helper()
	ctx := context.Background()
	w := newSwapWorld(t, c)
	rel := swapRelease(t, w, "c2", c.file)
	checkPlan(t, planOf(t, w, rel), c)

	drop := failWrite(t, w, table, event, when)
	j, err := w.orch.Promote(ctx, nil, w.env, rel)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Failed {
		t.Errorf("promote: job %s, want failed", j.State)
	}
	t.Logf("after the failed promote: stored=%v", storedOf(t, w, swapHost))
	if !privateOf(t, w, swapHost) {
		t.Errorf("failed promote left %s public: stored=%v", swapHost, storedOf(t, w, swapHost))
	}
	for _, a := range c.also {
		if !slices.Contains(storedOf(t, w, swapHost), a) {
			t.Errorf("failed promote: stored %v, want %q", storedOf(t, w, swapHost), a)
		}
	}

	drop()
	pl := planOf(t, w, rel)
	if len(pl.Opens) != 0 || len(pl.Blockers) != 0 {
		t.Errorf("next plan opens %v blockers %v, want none", pl.Opens, pl.Blockers)
	}
	j, err = w.orch.Promote(ctx, nil, w.env, rel)
	must(t, err)
	if j = w.wait(t, j.ID); j.State != job.Done {
		t.Fatalf("rerun by hand: job %s %q", j.State, j.Error)
	}
	if !privateOf(t, w, swapHost) {
		t.Errorf("rerun made %s public: stored=%v", swapHost, storedOf(t, w, swapHost))
	}
	for _, g := range c.gone {
		if slices.Contains(storedOf(t, w, swapHost), g) {
			t.Errorf("rerun: stored %v, want %q gone", storedOf(t, w, swapHost), g)
		}
	}
}

// TestPathSwapKeepsPrivate: a stack file swaps the only private row of a host
// for another path and names no ingress. The new row keeps the private pick.
func TestPathSwapKeepsPrivate(t *testing.T) {
	t.Parallel()
	t.Run("one tile edge zone", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			zone:    "edge",
			stored:  []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
			file:    []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", ""}}}},
			wantRow: `mon /b ingress="tailscale"`,
			gone:    []string{`mon /a ingress="tailscale"`},
		})
	})
	t.Run("one tile direct zone", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			stored:  []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
			file:    []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", ""}}}},
			wantRow: `mon /b ingress="tailscale"`,
			gone:    []string{`mon /a ingress="tailscale"`},
		})
	})
	t.Run("across tiles, losing tile sorts first", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			zone:    "edge",
			stored:  []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/a", "tailscale"}}}, {slug: "web"}},
			file:    []swapTile{{slug: "api"}, {slug: "web", rows: []swapRow{{swapHost, "/b", ""}}}},
			wantRow: `web /b ingress="tailscale"`,
			gone:    []string{`api /a ingress="tailscale"`},
		})
	})
	t.Run("across tiles, losing tile sorts last", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			zone:    "edge",
			stored:  []swapTile{{slug: "api"}, {slug: "web", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
			file:    []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/b", ""}}}, {slug: "web"}},
			wantRow: `api /b ingress="tailscale"`,
			gone:    []string{`web /a ingress="tailscale"`},
		})
	})
}

// TestPathSwapSameFileTwice: the file of TestPathSwapKeepsPrivate promoted a
// second time changes nothing and asks nothing.
func TestPathSwapSameFileTwice(t *testing.T) {
	t.Parallel()
	runRepeat(t, swapCase{
		zone:    "edge",
		stored:  []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
		file:    []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", ""}}}},
		warn:    true,
		wantRow: `mon /b ingress="tailscale"`,
		gone:    []string{`mon /a ingress="tailscale"`},
	})
}

// TestPathSwapNewPathNextToKept: a new path without ingress is added next to a
// private row the file keeps without naming its ingress.
func TestPathSwapNewPathNextToKept(t *testing.T) {
	t.Parallel()
	runRepeat(t, swapCase{
		zone:      "edge",
		stored:    []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
		file:      []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", ""}, {swapHost, "/c", ""}}}},
		warn:      true,
		warnFirst: true,
		wantRow:   `mon /c ingress="tailscale"`,
		also:      []string{`mon /a ingress="tailscale"`},
	})
}

// TestPathSwapStopFirstAddition: web's addition fails after api's new row is
// in. Every old row stays and the rerun asks nothing.
func TestPathSwapStopFirstAddition(t *testing.T) {
	t.Parallel()
	runStop(t, swapCase{
		zone:   "edge",
		stored: []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/a", "tailscale"}}}, {slug: "web", rows: []swapRow{{swapHost, "/x", "tailscale"}}}},
		file:   []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/b", ""}}}, {slug: "web", rows: []swapRow{{swapHost, "/y", ""}}}},
		also:   []string{`api /a ingress="tailscale"`, `web /x ingress="tailscale"`, `api /b ingress="tailscale"`},
		gone:   []string{`api /a ingress="tailscale"`, `web /x ingress="tailscale"`},
	}, "domains", "INSERT", "NEW.path = '/y'")
}

// TestPathSwapStopAfterAdditions: the additions are in, the first removal
// (api's /a) fails.
func TestPathSwapStopAfterAdditions(t *testing.T) {
	t.Parallel()
	runStop(t, swapCase{
		zone:   "edge",
		stored: []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/a", "tailscale"}}}, {slug: "web", rows: []swapRow{{swapHost, "/x", "tailscale"}}}},
		file:   []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/b", ""}}}, {slug: "web", rows: []swapRow{{swapHost, "/y", ""}}}},
		also:   []string{`api /a ingress="tailscale"`, `web /x ingress="tailscale"`, `api /b ingress="tailscale"`, `web /y ingress="tailscale"`},
		gone:   []string{`api /a ingress="tailscale"`, `web /x ingress="tailscale"`},
	}, "domains", "DELETE", "OLD.path = '/a'")
}

// TestPathSwapStopAfterRemovals: the removals are done, the environment's
// release write (after them) fails.
func TestPathSwapStopAfterRemovals(t *testing.T) {
	t.Parallel()
	runStop(t, swapCase{
		zone:   "edge",
		stored: []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/a", "tailscale"}}}, {slug: "web", rows: []swapRow{{swapHost, "/x", "tailscale"}}}},
		file:   []swapTile{{slug: "api", rows: []swapRow{{swapHost, "/b", ""}}}, {slug: "web", rows: []swapRow{{swapHost, "/y", ""}}}},
		also:   []string{`api /b ingress="tailscale"`, `web /y ingress="tailscale"`},
		gone:   []string{`api /a ingress="tailscale"`, `web /x ingress="tailscale"`},
	}, "environments", "UPDATE", "NEW.slug = 'dev'")
}

// TestPathSwapDeletedTile: the file deletes the tile that holds the private
// row. The new row on the other tile keeps nothing it is not given.
func TestPathSwapDeletedTile(t *testing.T) {
	t.Parallel()
	runSwap(t, swapCase{
		zone:    "edge",
		stored:  []swapTile{{slug: "old", rows: []swapRow{{swapHost, "/a", "tailscale"}}}, {slug: "web"}},
		file:    []swapTile{{slug: "web", rows: []swapRow{{swapHost, "/b", ""}}}},
		wantRow: `web /b ingress="tailscale"`,
		gone:    []string{`old /a ingress="tailscale"`},
	})
}

// TestPathSwapDirectNamedOpens: the new path names direct, so the host opens.
func TestPathSwapDirectNamedOpens(t *testing.T) {
	t.Parallel()
	t.Run("host", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			zone:   "edge",
			opens:  true,
			stored: []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
			file:   []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", "direct"}}}},
			gone:   []string{`mon /a ingress="tailscale"`},
		})
	})
	t.Run("kept row beside a new direct row", func(t *testing.T) {
		t.Parallel()
		runSwap(t, swapCase{
			zone:   "edge",
			opens:  true,
			stored: []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
			file:   []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", ""}, {swapHost, "/b", "direct"}}}},
		})
	})
	t.Run("pr env is blocked", func(t *testing.T) {
		t.Parallel()
		c := swapCase{
			zone:   "edge",
			pr:     true,
			stored: []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
			file:   []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", "direct"}}}},
		}
		w := newSwapWorld(t, c)
		rel := swapRelease(t, w, "c2", c.file)
		pl := planOf(t, w, rel)
		if !strings.Contains(strings.Join(pl.Blockers, "\n"), "cannot change who can reach") {
			t.Errorf("blockers = %v, want the PR env refused", pl.Blockers)
		}
	})
}

// TestPathSwapGuardKeepsPrivate: a private row of another stack of the org
// stays private through the swap and a second promote.
func TestPathSwapGuardKeepsPrivate(t *testing.T) {
	t.Parallel()
	runRepeat(t, swapCase{
		zone:    "edge",
		other:   true,
		stored:  []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
		file:    []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/b", ""}}}},
		warn:    true,
		wantRow: `mon /b ingress="tailscale"`,
		gone:    []string{`mon /a ingress="tailscale"`},
		also:    []string{`web /c ingress="tailscale"`},
	})
}

// TestPathSwapUntouchedWhileTailscaleOff: a file that leaves a private row as
// it is is not blocked, even with tailscale not connected.
func TestPathSwapUntouchedWhileTailscaleOff(t *testing.T) {
	t.Parallel()
	runSwap(t, swapCase{
		zone:    "edge",
		stored:  []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", "tailscale"}}}},
		file:    []swapTile{{slug: "mon", rows: []swapRow{{swapHost, "/a", ""}}}},
		warn:    true,
		wantRow: `mon /a ingress="tailscale"`,
	})
}

// TestPathSwapTileMove: the host and path move from tile api to tile web
// unchanged: the file is blocked as already routed.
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
	pl := planOf(t, w, rel)
	if !strings.Contains(strings.Join(pl.Blockers, "\n"), "already routed to another tile") {
		t.Errorf("blockers = %v, want the path already routed", pl.Blockers)
	}
	if j, err := w.orch.Promote(ctx, nil, w.env, rel); err == nil {
		w.wait(t, j.ID)
	}
	if !privateOf(t, w, swapHost) {
		t.Errorf("blocked file made %s public", swapHost)
	}
}
