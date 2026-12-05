package promote

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// An address's tile_ingress goes through CheckTileIngress, lands on the row,
// shows as a detail row when it moves, survives an apply of a file that
// leaves the key out only as "default", and export then plan is clean.
func TestFileTileIngress(t *testing.T) {
	w := setup(t)
	w.f.CheckTileIngress = func(_ context.Context, _, host, name string) error {
		if name != "proxy" && name != "direct" {
			return errs.Invalidf("tile_ingress", "Unknown tile ingress %q. Choose one of: direct, proxy.", name)
		}
		return nil
	}
	addr := func(extra string) string {
		return "host: shop.acme.dev\n          " + extra
	}

	w.files["c1"] = autoFile(addr("tile_ingress: tunnel"), "")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "Unknown tile ingress") {
		t.Fatalf("blockers = %v", p.Blockers)
	}

	w.files["c2"] = autoFile(addr("tile_ingress: Proxy"), "")
	r := w.release(t, "c2")
	_, err = w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil)
	must(t, err)
	ds, err := w.f.D.Domains.ListByTile(ctx, w.tileIn(t, w.dev, "api").ID)
	must(t, err)
	if len(ds) != 1 || ds[0].TileIngress != "proxy" {
		t.Fatalf("rows = %+v", ds)
	}
	w.running(w.tileIn(t, w.dev, "api"))
	again, err := w.f.Plan(ctx, w.dev.ID, r.ID, io.Discard)
	must(t, err)
	if strings.Contains(kinds(again), "domain") {
		t.Errorf("re-plan = %s", kinds(again))
	}

	out, _, err := w.f.Export(ctx, w.st.ID, w.dev.ID)
	must(t, err)
	if !strings.Contains(string(out), "tile_ingress: proxy") {
		t.Errorf("export lacks the key:\n%s", out)
	}

	w.files["c3"] = autoFile("host: shop.acme.dev", "")
	p, err = w.f.Plan(ctx, w.dev.ID, w.release(t, "c3").ID, io.Discard)
	must(t, err)
	var det string
	for _, c := range p.Changes {
		if c.Kind == "domain" {
			det = c.Details
		}
	}
	if !strings.Contains(det, "tile ingress: proxy to domain default (the node's address becomes public)") {
		t.Errorf("details = %q", det)
	}
}

// A stack's own domain resource is never a managed domain's.
func TestStackReservationTileIngressRefused(t *testing.T) {
	w := setup(t)
	w.files["c1"] = autoFile("host: shop.acme.dev", "host: acme.dev\n    tile_ingress: proxy")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "acme.dev is not managed by a DNS connector.") {
		t.Fatalf("blockers = %v", p.Blockers)
	}
}

// Two entries of one host that name different tile_ingress values are
// refused at plan time; one that names none is fine.
func TestFileTileIngressOnePerHost(t *testing.T) {
	w := setup(t)
	rows := func(a, b string) string {
		return "host: shop.acme.dev\n          " + a + "\n        - host: shop.acme.dev\n          path: /api\n          " + b
	}
	w.files["c1"] = autoFile(rows("tile_ingress: proxy", "tile_ingress: direct"), "")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "shop.acme.dev names tile_ingress proxy and direct") {
		t.Fatalf("blockers = %v", p.Blockers)
	}
	w.files["c2"] = autoFile(rows("tile_ingress: proxy", "tile_ingress: proxy"), "")
	p, err = w.f.Plan(ctx, w.dev.ID, w.release(t, "c2").ID, io.Discard)
	must(t, err)
	if strings.Contains(strings.Join(p.Blockers, "|"), "tile_ingress") {
		t.Fatalf("blockers = %v", p.Blockers)
	}
}

// One entry of a host names tile_ingress and another names none: the one
// that names none takes it, in either order, so applying and planning again
// changes nothing, and the export of the result plans clean too.
func TestFileTileIngressMixedEntriesHoldSteady(t *testing.T) {
	for i, rows := range []string{
		"host: shop.acme.dev\n          tile_ingress: proxy\n        - host: shop.acme.dev\n          path: /api",
		"host: shop.acme.dev\n        - host: shop.acme.dev\n          path: /api\n          tile_ingress: proxy",
	} {
		w := setup(t)
		w.f.CheckTileIngress = func(_ context.Context, _, _, _ string) error { return nil }
		w.files["c1"] = autoFile(rows, "")
		r := w.release(t, "c1")
		_, err := w.f.Apply(ctx, w.dev.ID, r.ID, io.Discard, nil)
		must(t, err)
		ds, err := w.f.D.Domains.ListByTile(ctx, w.tileIn(t, w.dev, "api").ID)
		must(t, err)
		if len(ds) != 2 || ds[0].TileIngress != "proxy" || ds[1].TileIngress != "proxy" {
			t.Fatalf("case %d: rows = %+v", i, ds)
		}
		w.running(w.tileIn(t, w.dev, "api"))
		again, err := w.f.Plan(ctx, w.dev.ID, r.ID, io.Discard)
		must(t, err)
		if strings.Contains(kinds(again), "domain") {
			t.Errorf("case %d: re-plan = %s", i, kinds(again))
		}
		out, _, err := w.f.Export(ctx, w.st.ID, w.dev.ID)
		must(t, err)
		w.files["c2"] = string(out)
		p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c2").ID, io.Discard)
		must(t, err)
		if strings.Contains(kinds(p), "domain") || len(p.Blockers) > 0 {
			t.Errorf("case %d: export plan = %s %v", i, kinds(p), p.Blockers)
		}
	}
}

// A host another org's tile holds is a blocker on any path, as it is for the
// panel's own attach.
func TestFileDomainOnOtherOrgHostBlocked(t *testing.T) {
	w := setup(t)
	var asked []string
	w.f.CheckOtherOrgHost = func(_ context.Context, _, orgID, host string) error {
		asked = append(asked, orgID+" "+host)
		if host == "shop.acme.dev" {
			return errs.Conflictf("%s is in use by another organization.", host)
		}
		return nil
	}
	w.files["c1"] = autoFile("host: shop.acme.dev", "")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "shop.acme.dev is in use by another organization.") {
		t.Errorf("blockers = %v, asked %v", p.Blockers, asked)
	}
}

// A file that drops a proxied address's tile_ingress carries an impact, so a
// clean-only promote skips it for review.
func TestFileDroppingTileIngressIsRisky(t *testing.T) {
	w := setup(t)
	w.f.CheckTileIngress = func(context.Context, string, string, string) error { return nil }
	w.files["c1"] = autoFile("host: shop.acme.dev\n          tile_ingress: proxy", "")
	_, err := w.f.Apply(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard, nil)
	must(t, err)
	w.running(w.tileIn(t, w.dev, "api"))
	w.files["c2"] = autoFile("host: shop.acme.dev", "")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c2").ID, io.Discard)
	must(t, err)
	var got string
	for _, c := range p.Changes {
		if c.Kind == "domain" {
			got = c.Impact
		}
	}
	if got != "the node's address becomes public" {
		t.Errorf("impact = %q", got)
	}
}

// The server lock's refusal is asked for a new row or a changed name, never
// for a row that already has the name.
func TestFileIngressLockRefusesANewNameOnly(t *testing.T) {
	w := setup(t)
	w.f.CheckTileIngress = func(context.Context, string, string, string) error { return nil }
	refuse := func(context.Context, string, string, string) error { return errs.Conflictf("locked") }
	w.f.CheckIngressLock = refuse
	w.files["c1"] = autoFile("host: shop.acme.dev\n          tile_ingress: proxy", "")
	p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if !strings.Contains(strings.Join(p.Blockers, "|"), "shop.acme.dev: locked") {
		t.Fatalf("a new name under the lock: blockers = %v", p.Blockers)
	}
	w.f.CheckIngressLock = nil
	_, err = w.f.Apply(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard, nil)
	must(t, err)
	w.running(w.tileIn(t, w.dev, "api"))
	w.f.CheckIngressLock = refuse
	p, err = w.f.Plan(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard)
	must(t, err)
	if len(p.Blockers) > 0 {
		t.Errorf("an existing row was refused: %v", p.Blockers)
	}
}

func impactOf(p Plan) string {
	for _, c := range p.Changes {
		if c.Kind == "domain" {
			return c.Impact
		}
	}
	return ""
}

// What goes public is judged by the effective ingress, the zone's default
// included: naming direct over a proxied default does, dropping a name that
// the default repeats does not.
func TestFileImpactFollowsTheEffectiveIngress(t *testing.T) {
	for _, c := range []struct {
		name, before, after, want string
	}{
		{"explicit direct over a proxied default", "", "\n          tile_ingress: direct", publicImpact},
		{"dropping a name the default repeats", "\n          tile_ingress: proxy", "", ""},
		{"dropping a name under a direct default", "\n          tile_ingress: proxy", "", publicImpact},
	} {
		w := setup(t)
		w.f.CheckTileIngress = func(context.Context, string, string, string) error { return nil }
		def := "proxy"
		if c.want == publicImpact && strings.Contains(c.name, "direct default") {
			def = "direct"
		}
		w.f.EffectiveIngress = func(_ context.Context, _, _, explicit string) (string, error) {
			if explicit != "" {
				return explicit, nil
			}
			return def, nil
		}
		w.files["c1"] = autoFile("host: shop.acme.dev"+c.before, "")
		_, err := w.f.Apply(ctx, w.dev.ID, w.release(t, "c1").ID, io.Discard, nil)
		must(t, err)
		w.running(w.tileIn(t, w.dev, "api"))
		w.files["c2"] = autoFile("host: shop.acme.dev"+c.after, "")
		p, err := w.f.Plan(ctx, w.dev.ID, w.release(t, "c2").ID, io.Discard)
		must(t, err)
		if got := impactOf(*p); got != c.want {
			t.Errorf("%s: impact = %q, want %q", c.name, got, c.want)
		}
	}
}
