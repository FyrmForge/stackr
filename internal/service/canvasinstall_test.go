package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func installCard(v service.GraphView, id string) (service.GraphNode, bool) {
	for _, n := range v.Nodes {
		if n.ID == "xinstall:"+id {
			return n, true
		}
	}
	return service.GraphNode{}, false
}

// An org level install is one card among the org's connector cards: label,
// "version · node", the connector kind, a status word. It sits on its org's
// map only, draws no line, and a server level install is not there.
func TestCanvasInstallCardOrg(t *testing.T) {
	t.Parallel()
	env := servicetest.New(t)
	ctx := context.Background()
	acme, other := env.Org(t, "acme"), env.Org(t, "other")
	own := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "Acme DNS", Version: "1.2.0"})
	foreign := env.Install(t, servicetest.InstallSpec{Org: &other, Label: "Other DNS"})
	srv := env.Install(t, servicetest.InstallSpec{Label: "Server DNS"})

	v, err := env.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasOrg, ID: acme}, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	n, ok := installCard(v, own)
	if !ok || n.Kind != "xinstall" || n.Name != "Acme DNS" || n.Slug != own || n.System || n.Status != "stopped" ||
		!strings.HasPrefix(n.Detail, "1.2.0 · ") || len(n.Detail) <= len("1.2.0 · ") {
		t.Fatalf("org card = %+v, %v", n, ok)
	}
	if _, ok := installCard(v, foreign); ok {
		t.Error("another org's install is on this map")
	}
	if _, ok := installCard(v, srv); ok {
		t.Error("a server level install is on an org map")
	}
	for _, e := range v.Edges {
		if strings.Contains(e.From+e.To, own) {
			t.Errorf("the install card has a line: %+v", e)
		}
	}
}

// The card's word follows the install: a young one starts, one with a running
// container runs, one with an open problem warns, one that is long gone stops.
func TestCanvasInstallWords(t *testing.T) {
	t.Parallel()
	env := servicetest.New(t)
	ctx := context.Background()
	acme := env.Org(t, "acme")
	young := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "A young", Created: time.Now()})
	run := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "B run"})
	warn := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "C warn"})
	stop := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "D stop"})
	env.RunInstall(run, time.Now().Add(-time.Hour))
	env.RunInstall(warn, time.Now().Add(-time.Hour))
	env.InstallProblem(t, warn, "quota", "Quota is low.", time.Now())

	word := func() map[string]string {
		v, err := env.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasOrg, ID: acme}, service.ShowAll)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, id := range []string{young, run, warn, stop} {
			n, _ := installCard(v, id)
			out[id] = n.Status
		}
		return out
	}
	got := word()
	if got[young] != "starting" || got[run] != "running" || got[warn] != "warning" || got[stop] != "stopped" {
		t.Fatalf("words = %v", got)
	}
	// the card follows a change on the next read: no reload, no event of its own
	env.InstallProblem(t, run, "x", "It is slow.", time.Now())
	if word()[run] != "warning" {
		t.Error("a problem that opened did not show on the card")
	}
}

// A server level install is a card on the top map: an admin sees every one
// and may open it; someone else sees one only when a connection of its kind
// is shared with one of their orgs, and cannot open it.
func TestCanvasInstallCardTop(t *testing.T) {
	t.Parallel()
	env := servicetest.New(t)
	ctx := context.Background()
	acme, other := env.Org(t, "acme"), env.Org(t, "other")
	adm := env.User(t, "admin@x.test", true)
	member := env.User(t, "member@x.test", false)
	env.Member(t, acme, member, "member")
	shared := env.Install(t, servicetest.InstallSpec{Label: "Shared DNS", Version: "2.0.0"})
	hidden := env.Install(t, servicetest.InstallSpec{Label: "Hidden DNS"})
	toOther := env.Install(t, servicetest.InstallSpec{Label: "Other only"})
	orgOwn := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "Org level"})
	env.SharedConnection(t, shared, acme)
	env.SharedConnection(t, toOther, other)

	top := func(user string) service.GraphView {
		v, err := env.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasHome, ID: user}, service.ShowAll)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := top(adm)
	for _, id := range []string{shared, hidden, toOther} {
		n, ok := installCard(v, id)
		if !ok || n.Slug != id || n.Kind != "xinstall" {
			t.Errorf("admin: card %s = %+v, %v", id, n, ok)
		}
	}
	if n, _ := installCard(v, shared); !strings.HasPrefix(n.Detail, "2.0.0 · ") || n.Name != "Shared DNS" {
		t.Errorf("admin card = %+v", n)
	}
	if _, ok := installCard(v, orgOwn); ok {
		t.Error("an org level install is on the top map")
	}

	v = top(member)
	n, ok := installCard(v, shared)
	if !ok || n.Slug != "" || n.Name != "Shared DNS" {
		t.Errorf("member: shared card = %+v, %v (want drawn, not openable)", n, ok)
	}
	for _, id := range []string{hidden, toOther, orgOwn} {
		if _, ok := installCard(v, id); ok {
			t.Errorf("member sees install %s", id)
		}
	}
	// shared with every org counts too
	env.SharedConnection(t, hidden, "")
	if n, ok := installCard(top(member), hidden); !ok || n.Slug != "" {
		t.Errorf("member: share-all card = %+v, %v", n, ok)
	}

	// a DNS connection is not shared as a connection: its domains say who
	// may use them, and that is enough to see the card (still not openable)
	viaDomain := env.Install(t, servicetest.InstallSpec{Label: "Domain DNS"})
	notMine := env.Install(t, servicetest.InstallSpec{Label: "Not mine"})
	for id, org := range map[string]string{viaDomain: acme, notMine: other} {
		cid := env.SharedConnection(t, id, org)
		if err := env.Store.Connectors.SetShares(ctx, cid, nil); err != nil {
			t.Fatal(err)
		}
		if err := env.Store.DNSDomains.Create(ctx, store.DNSDomain{ID: "d-" + cid, ConnectorID: cid, Name: id[:8] + ".dev", OrgIDs: store.StringList{org}}); err != nil {
			t.Fatal(err)
		}
	}
	v = top(member)
	if n, ok := installCard(v, viaDomain); !ok || n.Slug != "" || strings.Contains(n.Detail, "·") {
		t.Errorf("member: a domain of the kind is usable, card = %+v, %v (want drawn, not openable, no node)", n, ok)
	}
	if _, ok := installCard(v, notMine); ok {
		t.Error("member sees an install whose domain only another org may use")
	}
}

// A card is placed like the others and its position is saved by the same
// drop; the card keeps clear of its neighbours.
func TestCanvasInstallPlacement(t *testing.T) {
	t.Parallel()
	env := servicetest.New(t)
	ctx := context.Background()
	acme := env.Org(t, "acme")
	a := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "A"})
	b := env.Install(t, servicetest.InstallSpec{Org: &acme, Label: "B"})
	s := service.CanvasScope{Kind: service.CanvasOrg, ID: acme}
	v, err := env.Orch.Canvas(ctx, s, service.ShowAll)
	if err != nil {
		t.Fatal(err)
	}
	na, _ := installCard(v, a)
	nb, _ := installCard(v, b)
	if na.W == 0 || na.H == 0 || (na.X == nb.X && na.Y == nb.Y) {
		t.Fatalf("cards overlap or have no size: %+v %+v", na, nb)
	}
	if err := env.Orch.SetPosition(ctx, s, "xinstall:"+a, service.Point{X: 1100, Y: 660}); err != nil {
		t.Fatal(err)
	}
	if v, err = env.Orch.Canvas(ctx, s, service.ShowAll); err != nil {
		t.Fatal(err)
	}
	if na, _ = installCard(v, a); na.X != 1100 || na.Y != 660 || !na.Saved {
		t.Errorf("dropped card = %+v", na)
	}
}

func TestCanvasInstallLifecycleWords(t *testing.T) {
	t.Parallel()
	env := servicetest.New(t)
	ctx := t.Context()
	org := env.Org(t, "acme")
	for _, tc := range []struct{ stage, status, word string }{
		{"install", "queued", "installing"},
		{"upgrade", "running", "updating"},
		{"remove", "ready", "removing"},
		{"remove", "attention", "warning"},
	} {
		id := env.Install(t, servicetest.InstallSpec{Org: &org, Label: tc.word})
		in, err := env.Store.ConnectorInstalls.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if err := env.Store.ConnectorLifecycleRuns.Create(ctx, store.ConnectorLifecycleRun{
			ID: id, InstallID: id, Stage: tc.stage, Status: tc.status, Version: 1, Generation: 1,
			Image: in.Image, ImageDigest: in.Digest, Manifest: in.Manifest, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		view := service.ConnectorInstallView{Lifecycle: &service.ConnectorLifecycleView{Stage: tc.stage, Status: tc.status}}
		if got := view.Word(); got != tc.word {
			t.Errorf("drawer word for %s/%s = %q, want %q", tc.stage, tc.status, got, tc.word)
		}
		graph, err := env.Orch.Canvas(ctx, service.CanvasScope{Kind: service.CanvasOrg, ID: org}, service.ShowAll)
		if err != nil {
			t.Fatal(err)
		}
		card, found := installCard(graph, id)
		if !found || card.Status != tc.word {
			t.Errorf("canvas word for %s/%s = %q (found %t), want %q", tc.stage, tc.status, card.Status, found, tc.word)
		}
	}
}
