package service_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

const (
	catAcme = "https://lists.example.com/acme.yml"
	catBeta = "https://lists.example.com/beta.yml"
	// catAcme2 is another address of a list named Acme, as after a move.
	catAcme2 = "https://lists.example.com/acme2.yml"
)

// catalogReader answers the lists it holds; any other address is a 404.
type catalogReader map[string]string

func (c catalogReader) RoundTrip(r *http.Request) (*http.Response, error) {
	body, ok := c[r.URL.String()]
	code := http.StatusOK
	if !ok {
		code = http.StatusNotFound
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

func catalogBody(name string) string {
	return "catalog: 1\nname: " + name + "\nentries: []\n"
}

func newCatalogRig(t *testing.T) fileRig {
	t.Helper()
	g := servicetest.NewGit(t)
	client := &http.Client{Transport: catalogReader{catAcme: catalogBody("Acme"), catAcme2: catalogBody("Acme"), catBeta: catalogBody("Beta")}}
	env := servicetest.NewWith(t, []service.Option{g.Option(), service.WithCatalogClient(client)})
	return fileRig{env: env, g: g, conn: env.ServerConnector(t, "gh", "whsec")}
}

// The lists a file names are added and switched, and the file plans clean after.
func TestServerFileCatalogsApply(t *testing.T) {
	ctx := context.Background()
	r := newCatalogRig(t)
	file := "version: 1\ncatalogs:\n  builtin: false\n  lists:\n    - url: " + catAcme + "\n    - url: " + catBeta + "\n      enabled: false\n"
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)

	out, err := r.env.Orch.ExportServerConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"builtin: false", "url: " + catAcme, "url: " + catBeta, "enabled: false"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("export lacks %q:\n%s", want, out)
		}
	}
	pv, err := r.env.Orch.PreviewServerConfig(ctx, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if len(pv.Changes) != 0 || len(pv.Blockers) != 0 {
		t.Errorf("applied file plans again: %+v", pv)
	}
}

// A list that cannot be read fails its row with the reason.
func TestServerFileCatalogUnreadable(t *testing.T) {
	ctx := context.Background()
	r := newCatalogRig(t)
	file := "version: 1\ncatalogs:\n  lists:\n    - url: https://lists.example.com/missing.yml\n"
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	var last service.ServerPlan
	eventually(t, "server plan ended", func() bool {
		p, err := r.env.Orch.ServerPlan(ctx, pl.ID)
		if err != nil {
			t.Fatal(err)
		}
		last = p
		return p.Status == "applied" || p.Status == "error"
	})
	if last.Status != "error" || !strings.Contains(last.Error, "There is no file at that address.") {
		t.Errorf("status = %s, error = %q; want error with the 404 reason", last.Status, last.Error)
	}
}

// An own list the file stops naming stays until its removal row is ticked.
func TestServerFileCatalogRemovalIsTicked(t *testing.T) {
	ctx := context.Background()
	r := newCatalogRig(t)
	add := "version: 1\ncatalogs:\n  lists:\n    - url: " + catAcme + "\n"
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte(add))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)

	drop := "version: 1\ncatalogs:\n  lists: []\n"
	key := "catalog:" + catAcme
	pv, err := r.env.Orch.PreviewServerConfig(ctx, []byte(drop))
	if err != nil {
		t.Fatal(err)
	}
	if len(pv.Changes) != 1 || !pv.Changes[0].Optional || pv.Changes[0].Key != key {
		t.Fatalf("want one unticked removal keyed %s, got %+v", key, pv.Changes)
	}
	pl, err = r.env.Orch.PlanServerFile(ctx, []byte(drop))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Keep: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	if out, _ := r.env.Orch.ExportServerConfig(ctx); !strings.Contains(string(out), catAcme) {
		t.Errorf("an unticked removal dropped the list:\n%s", out)
	}

	pl, err = r.env.Orch.PlanServerFile(ctx, []byte(drop))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Ticked: []string{key}}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	if out, _ := r.env.Orch.ExportServerConfig(ctx); strings.Contains(string(out), catAcme) {
		t.Errorf("the ticked removal kept the list:\n%s", out)
	}
}

// A list that keeps its name and moves to another address: the old list is
// removed first, then the new address is added.
func TestServerFileCatalogAddressChange(t *testing.T) {
	ctx := context.Background()
	r := newCatalogRig(t)
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\ncatalogs:\n  lists:\n    - url: "+catAcme+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)

	moved := "version: 1\ncatalogs:\n  lists:\n    - url: " + catAcme2 + "\n"
	pl, err = r.env.Orch.PlanServerFile(ctx, []byte(moved))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Ticked: []string{"catalog:" + catAcme}}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	out, err := r.env.Orch.ExportServerConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), catAcme2) || strings.Contains(string(out), catAcme) {
		t.Errorf("address not moved:\n%s", out)
	}
}

// A list that cannot be added fails the plan, and the rows before it (here a
// ticked removal) stay applied.
func TestServerFileCatalogFailureKeepsRows(t *testing.T) {
	ctx := context.Background()
	r := newCatalogRig(t)
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\ncatalogs:\n  lists:\n    - url: "+catAcme+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)

	file := "version: 1\ncatalogs:\n  lists:\n    - url: https://lists.example.com/missing.yml\n"
	pl, err = r.env.Orch.PlanServerFile(ctx, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Ticked: []string{"catalog:" + catAcme}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "server plan ended", func() bool {
		p, err := r.env.Orch.ServerPlan(ctx, pl.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p.Status == "applied" || p.Status == "error"
	})
	if p, _ := r.env.Orch.ServerPlan(ctx, pl.ID); p.Status != "error" {
		t.Fatalf("status = %s, want error", p.Status)
	}
	if out, _ := r.env.Orch.ExportServerConfig(ctx); strings.Contains(string(out), catAcme) {
		t.Errorf("the ticked removal was not applied before the failing list:\n%s", out)
	}
}

// catAdminP is an admin the hooks below act as.
func catAdminP(t *testing.T, r fileRig) *service.Principal {
	t.Helper()
	p, err := r.env.Orch.SessionPrincipal(context.Background(), r.env.User(t, "catalog-admin@test.com", true))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// catListID is the id of the list served at url.
func catListID(t *testing.T, r fileRig, admin *service.Principal, url string) string {
	t.Helper()
	ls, err := r.env.Orch.CatalogLists(context.Background(), admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.URL == url {
			return l.ID
		}
	}
	t.Fatalf("no list at %s", url)
	return ""
}

// planMovedMeanwhile plans file against the applied Acme list, then moves that
// list to catAcme2 after the compare, as an admin would while earlier steps run.
func planMovedMeanwhile(t *testing.T, r fileRig, admin *service.Principal, file string, ticked []string) service.ServerPlan {
	t.Helper()
	ctx := context.Background()
	id := catListID(t, r, admin, catAcme)
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	r.env.Orch.AfterCompareForTest(func() {
		if _, err := r.env.Orch.SetCatalogListURL(ctx, admin, id, catAcme2); err != nil {
			t.Error(err)
		}
	})
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Ticked: ticked}); err != nil {
		t.Fatal(err)
	}
	var last service.ServerPlan
	eventually(t, "server plan ended", func() bool {
		p, err := r.env.Orch.ServerPlan(ctx, pl.ID)
		if err != nil {
			t.Fatal(err)
		}
		last = p
		return p.Status == "applied" || p.Status == "error"
	})
	return last
}

// A switch or a removal the plan made by address does not reach a list that
// moved to another address meanwhile: the apply stops and names the host.
func TestServerFileCatalogMovedMeanwhile(t *testing.T) {
	ctx := context.Background()
	const moved = "changed since this plan was made"
	for name, c := range map[string]struct {
		file   string
		ticked []string
	}{
		"switch": {"version: 1\ncatalogs:\n  lists:\n    - url: " + catAcme + "\n      enabled: false\n", nil},
		"remove": {"version: 1\ncatalogs:\n  lists: []\n", []string{"catalog:" + catAcme}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCatalogRig(t)
			admin := catAdminP(t, r)
			pl, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\ncatalogs:\n  lists:\n    - url: "+catAcme+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
				t.Fatal(err)
			}
			r.applied(t, pl.ID)

			last := planMovedMeanwhile(t, r, admin, c.file, c.ticked)
			if last.Status != "error" || !strings.Contains(last.Error, moved) || !strings.Contains(last.Error, "lists.example.com") {
				t.Fatalf("status = %s, error = %q; want the list moved, named by host", last.Status, last.Error)
			}
			ls, err := r.env.Orch.CatalogLists(ctx, admin)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range ls {
				if l.URL == catAcme2 && !l.Enabled {
					t.Fatalf("the switch reached the list that moved: %+v", l)
				}
			}
			if len(ls) != 2 {
				t.Fatalf("the removal reached the list that moved: %+v", ls)
			}
		})
	}
}

// A list the file adds switched off is written once, off. The audit keeps one
// add row saying on=false and no switch row.
func TestServerFileCatalogAddedOffIsOneWrite(t *testing.T) {
	ctx := context.Background()
	r := newCatalogRig(t)
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\ncatalogs:\n  lists:\n    - url: "+catBeta+"\n      enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	adds, _ := securitylog.New(r.env.Store.SecurityEvents).List(ctx, store.SecurityFilter{Action: securitylog.CatalogAdd})
	switches, _ := securitylog.New(r.env.Store.SecurityEvents).List(ctx, store.SecurityFilter{Action: securitylog.CatalogSwitch})
	if len(adds) != 1 || !strings.Contains(adds[0].Detail, "on=false") || len(switches) != 0 {
		t.Fatalf("adds = %+v, switches = %+v; want one add saying on=false and no switch", adds, switches)
	}
}
