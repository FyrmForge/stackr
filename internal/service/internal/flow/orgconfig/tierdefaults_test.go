package orgconfig_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/orgconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

func parseTiers(t *testing.T, body string) *orgconfig.File {
	t.Helper()
	f, err := orgconfig.Parse([]byte(v1 + body))
	if err != nil {
		t.Fatalf("%v\n%s", err, body)
	}
	return f
}

const tierDefaults = "tiers:\n  dev: {locked: false}\n  prod:\n    locked: true\n    tile_ingress: proxy\n    pin: eu-prod\n  pr:\n    tile_ingress: direct\n"

// pr carries only tile_ingress, is no tier, and survives a round trip.
func TestParseTierDefaultsAndPR(t *testing.T) {
	f := parseTiers(t, tierDefaults)
	if got := f.Tiers.Slugs(); len(got) != 2 || got[0] != "dev" || got[1] != "prod" {
		t.Errorf("tiers = %v, pr must not be one", got)
	}
	if p := f.Tiers[1]; p.TileIngress != "proxy" || p.Pin != "eu-prod" || !p.Locked {
		t.Errorf("prod = %+v", p)
	}
	if f.PRTileIngress != "direct" {
		t.Errorf("pr = %q", f.PRTileIngress)
	}
	for body, want := range map[string]string{
		"tiers:\n  dev:\n  pr: {locked: true}\n":          "tiers.pr takes only tile_ingress",
		"tiers:\n  dev:\n  pr: {pin: eu-prod}\n":          "tiers.pr takes only tile_ingress",
		"tiers:\n  dev:\n  pr: {tile_ingress: x, a: 1}\n": "a",
	} {
		if _, err := orgconfig.Parse([]byte(v1 + body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", body, err, want)
		}
	}
}

func TestExportTierDefaultsRoundTrip(t *testing.T) {
	l := tiersLive()
	l.Tiers[1].TileIngress = "proxy"
	l.TierPins = map[string]string{"prod": "eu-prod"}
	l.Org.PRTileIngress = "direct"
	out, err := orgconfig.Export(l)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"tile_ingress: proxy", "pin: eu-prod", "pr:\n        tile_ingress: direct"} {
		if !strings.Contains(string(out), strings.ReplaceAll(want, "\n        ", "\n    ")) && !strings.Contains(string(out), want) {
			t.Errorf("export lacks %q:\n%s", want, out)
		}
	}
	f, err := orgconfig.Parse(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	l.Placements = planfile.PlacementFacts{Known: map[string]planfile.PlacementFact{"eu-prod": {Open: true, HasNode: true, Online: true}}}
	if p := orgconfig.Diff(f, l); len(p.Changes) != 0 || p.Blocked() {
		t.Errorf("export diffs: %s %v", rowKinds(p), p.Blockers)
	}
}

func TestDiffTierDefaults(t *testing.T) {
	l := tiersLive()
	l.TierParams, l.PRParams = nil, nil
	l.Placements = planfile.PlacementFacts{Known: map[string]planfile.PlacementFact{"eu-prod": {Open: true, HasNode: true, Online: true}}}
	base := "tiers:\n  dev: {locked: false}\n  prod: {locked: true"
	file := func(prod, pr string) *orgconfig.File {
		return parseTiers(t, base+prod+"}\n"+pr)
	}
	if p := orgconfig.Diff(file("", ""), l); len(p.Changes) != 0 {
		t.Fatalf("nothing set: %s", rowKinds(p))
	}
	// an ingress default, with the flips it would cause as the impact
	l.IngressFlips = map[string][]string{"prod": {"www.acme.dev"}}
	p := orgconfig.Diff(file(", tile_ingress: proxy", ""), l)
	if got := rowKinds(p); got != "tier-ingress:prodnone>proxy" || !strings.Contains(p.Changes[0].Impact, "www.acme.dev") {
		t.Errorf("ingress: %s %+v", got, p.Changes)
	}
	if !p.Risky() {
		t.Error("a flip is not risky")
	}
	// a pin, with the envs it moves
	l.PinMoves = map[string]int{"prod": 2}
	p = orgconfig.Diff(file(", pin: eu-prod", ""), l)
	if got := rowKinds(p); got != "tier-pin:prodnone>eu-prod" || !strings.Contains(p.Changes[0].Impact, "2 env") {
		t.Errorf("pin: %s %+v", got, p.Changes)
	}
	// a pin the org cannot use blocks
	if p = orgconfig.Diff(file(", pin: nowhere", ""), l); !p.Blocked() {
		t.Errorf("unknown pin did not block: %s", rowKinds(p))
	}
	// the PR default is a row of its own, and a clear
	l.IngressFlips = nil
	p = orgconfig.Diff(file("", "  pr: {tile_ingress: direct}\n"), l)
	if got := rowKinds(p); got != "tier-ingress:prnone>direct" {
		t.Errorf("pr: %s", got)
	}
	l.Org.PRTileIngress = "direct"
	p = orgconfig.Diff(file("", ""), l)
	if got := rowKinds(p); got != "tier-ingress:prdirect>none" {
		t.Errorf("pr clear: %s", got)
	}
}

// A renamed tier keeps its pin: the file that renames it and names the same
// pin changes no pin (C9).
func TestMovedTierKeepsItsPin(t *testing.T) {
	l := tiersLive()
	l.TierUsers = nil
	l.TierPins = map[string]string{"prod": "eu-prod"}
	f := parseTiers(t, "tiers:\n  dev: {locked: false}\n  live:\n    locked: true\n    pin: eu-prod\nmoved:\n  - from: tier.prod\n    to: tier.live\n")
	p := orgconfig.Diff(f, l)
	if got := rowKinds(p); !strings.Contains(got, "tier-rename:prod>live") || strings.Contains(got, "tier-pin") {
		t.Errorf("rows = %q, want the rename and no pin change", got)
	}
	// and the rename's own impact says what it takes along
	l.Impact = map[string]string{"tier-rename:prod": "app.example.com becomes public"}
	p = orgconfig.Diff(parseTiers(t, "tiers:\n  dev: {locked: false}\n  live:\n    locked: true\n    pin: eu-prod\nmoved:\n  - from: tier.prod\n    to: tier.live\n"), l)
	if i := slices.IndexFunc(p.Changes, func(c orgconfig.Change) bool { return c.Kind == "tier-rename" }); i < 0 || !strings.Contains(p.Changes[i].Impact, "app.example.com becomes public") {
		t.Errorf("rename impact = %+v", p.Changes)
	}
}
