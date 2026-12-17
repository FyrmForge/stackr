package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// held is the tile's closed addresses as a screen asks for them.
func (w *world) held(t *testing.T, tl Tile) []HeldAddress {
	t.Helper()
	hs, err := w.orch.HeldAddresses(context.Background(), tl)
	must(t, err)
	return hs
}

// answers is what the built proxy config does for host at /: "503" (held),
// "login" (a proxy behind a forward auth), "app", or "none".
func (w *world) answers(t *testing.T, host string) string { return w.answersAt(t, host, "") }

// answersAt is answers for the route with exactly this path matcher ("" = none).
func (w *world) answersAt(t *testing.T, host, path string) string {
	t.Helper()
	cfgs, _ := w.orch.proxyConfigs(context.Background())
	for _, c := range cfgs {
		var cfg struct {
			Apps struct {
				HTTP struct {
					Servers map[string]struct {
						Routes []struct {
							Match []struct {
								Host []string `json:"host"`
								Path []string `json:"path"`
								Re   any      `json:"path_regexp"` // a copy for the ; and \ spellings, not the row's own route
							} `json:"match"`
							Handle []map[string]any `json:"handle"`
						} `json:"routes"`
					} `json:"servers"`
				} `json:"http"`
			} `json:"apps"`
		}
		must(t, json.Unmarshal(c, &cfg))
		for _, name := range []string{"https", "http"} {
			for _, r := range cfg.Apps.HTTP.Servers[name].Routes {
				if len(r.Match) == 0 || len(r.Handle) == 0 || !slices.Contains(r.Match[0].Host, host) || r.Match[0].Re != nil || (path == "") != (r.Match[0].Path == nil) || path != "" && r.Match[0].Path[0] != path {
					continue
				}
				switch last := r.Handle[len(r.Handle)-1]; last["handler"] {
				case "static_response":
					if last["body"] == "no running replica" { // the real route of a tile with no replica
						if len(r.Handle) > 1 {
							return "login"
						}
						return "app"
					}
					return "503"
				case "reverse_proxy":
					if len(r.Handle) > 1 {
						return "login"
					}
					return "app"
				}
			}
		}
	}
	return "none"
}

// A tile with two addresses, one waiting for an approval: only that one is
// failed, with its own reason; the other is served and ok.
func TestHeldAddressLeavesTheOtherServed(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	_, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "open.acme.dev"})
	must(t, err)
	if got := w.answers(t, "open.acme.dev") + w.answers(t, "mon.acme.dev"); got != "app503" {
		t.Fatalf("answers = %s", got)
	}
	for _, v := range w.view(t, mon) {
		switch v.Host {
		case "mon.acme.dev":
			if v.Status != DomainFailed || !strings.Contains(v.Reason, "needs a server admin's approval") {
				t.Errorf("waiting row = %+v", v)
			}
		default:
			if v.Status != DomainOK || v.Reason != "" {
				t.Errorf("%s = %+v", v.Host, v)
			}
		}
	}
	hs := w.held(t, mon)
	if len(hs) != 1 || hs[0].Addr != "mon.acme.dev" || !hs[0].NeedsApproval || !strings.Contains(hs[0].Why, "approval") {
		t.Fatalf("held = %+v", hs)
	}
	// the approval clears the row, the problem and the held list
	w.deployApprove(t, mon, "mon fwdauth:auth.lan@192.168.1.103:9091")
	if got := w.answers(t, "mon.acme.dev"); got != "login" {
		t.Fatalf("after approval: %s", got)
	}
	if len(w.held(t, mon)) != 0 || w.routeProblem(mon) {
		t.Fatal("the approval left a held address or its problem")
	}
	for _, v := range w.view(t, mon) {
		if v.Status != DomainOK {
			t.Errorf("%s reads %s after the approval", v.Host, v.Status)
		}
	}
}

// A working address changed to a waiting forward auth is held (503) in the
// built config: its path never falls to the open / of the same host.
func TestChangedToWaitingForwardAuthNeverServedOpen(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	_, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "mon.acme.dev"})
	must(t, err)
	admin, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "mon.acme.dev", Path: "/admin"})
	must(t, err)
	if got := w.answersAt(t, "mon.acme.dev", "/admin"); got != "app" {
		t.Fatalf("before: %s", got)
	}
	row, err := w.st.Domains.Get(ctx, admin.ID)
	must(t, err)
	row.ProxyJSON = `{"forward_auth":{"url":"http://auth.lan:9091/verify"}}`
	must(t, w.st.Domains.Update(ctx, row))
	if got := w.answersAt(t, "mon.acme.dev", "/admin"); got != "503" {
		t.Fatalf("a waiting /admin answers %s, never the app without its login", got)
	}
	if got := w.answers(t, "mon.acme.dev"); got != "app" {
		t.Fatalf("/ = %s", got)
	}
	if hs := w.held(t, mon); len(hs) != 1 || hs[0].Addr != "mon.acme.dev/admin" {
		t.Fatalf("held = %+v", hs)
	}
}

// Two held rows are both reported (rows, held list, one problem naming both)
// and the watch sees both auth hosts.
func TestTwoHeldRowsBothReported(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	dns.set("auth2.lan", "8.8.8.8")
	w.fwdDomain(t, ctx, mon, "one.acme.dev", "http://auth.lan:9091/verify")
	w.fwdDomain(t, ctx, mon, "two.acme.dev", "http://auth2.lan:9091/verify")
	dns.set("auth2.lan") // died since
	_, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "open.acme.dev"})
	must(t, err)
	w.proxyHosts2(t)
	hs := w.held(t, mon)
	if len(hs) != 2 || hs[0].Addr != "one.acme.dev" || hs[1].Addr != "two.acme.dev" || !hs[0].NeedsApproval || hs[1].NeedsApproval {
		t.Fatalf("held = %+v", hs)
	}
	for _, v := range w.view(t, mon) {
		if want := map[string]string{"one.acme.dev": DomainFailed, "two.acme.dev": DomainFailed, "open.acme.dev": DomainOK}[v.Host]; v.Status != want {
			t.Errorf("%s reads %s, want %s", v.Host, v.Status, want)
		}
	}
	p, _, _ := w.st.Settings.Get(ctx, problemKey(routeAlertKey(mon.ID)))
	if !strings.Contains(p, "Domain one.acme.dev: ") || !strings.Contains(p, "Domain two.acme.dev: ") {
		t.Errorf("problem = %s", p)
	}
	dead := w.orch.domApply.deadAuthHosts()
	if v, ok := dead["auth.lan"]; !ok || !v {
		t.Errorf("the watch misses the approval host: %v", dead)
	}
	if v, ok := dead["auth2.lan"]; !ok || v {
		t.Errorf("the watch misses the lookup host: %v", dead)
	}
}

// A request waits for auth.lan at .103; once the DNS answer is .104 the held
// row is for .104, which nobody has asked for: Review would point at the wrong
// address. Only a request for the very same host, port and address is asked.
func TestHeldAskedOnlyForTheSameAddress(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	j, err := w.orch.Deploy(ctx, mon.ID)
	must(t, err)
	w.waiting(t, j.ID)
	if hs := w.held(t, mon); len(hs) != 1 || !hs[0].Asked || hs[0].Offer != "review" {
		t.Fatalf("same address: %+v, want asked, review", hs)
	}
	dns.set("auth.lan", "192.168.1.104")
	w.proxyHosts2(t) // the next build holds the row for .104
	hs := w.held(t, mon)
	if len(hs) != 1 || !strings.Contains(hs[0].Target, "192.168.1.104") {
		t.Fatalf("after the move: %+v", hs)
	}
	if hs[0].Asked || hs[0].Offer != "deploy" {
		t.Fatalf("a request for .103 counted for .104: %+v, want not asked, deploy", hs[0])
	}
}

// A held row says Held (its reason is the closed line); a held row whose push
// also failed says the failure and not Held, so the screen shows both.
func TestHeldRowAndSeparateApplyError(t *testing.T) {
	t.Parallel()
	w, dns, mon, ctx := dnsRig(t)
	dns.set("auth.lan", "192.168.1.103")
	d := w.fwdDomain(t, ctx, mon, "mon.acme.dev", "http://auth.lan:9091/verify")
	if vs := w.view(t, mon); len(vs) != 1 || !vs[0].Held || vs[0].Status != DomainFailed {
		t.Fatalf("held row = %+v", vs)
	}
	w.orch.domApply.set(d.ID, applyState{why: "Proxy update failed on h4.", gen: w.orch.sync.Runs() + 5, tile: mon.ID, fin: true})
	vs := w.view(t, mon)
	if len(vs) != 1 || vs[0].Held || vs[0].Reason != "Proxy update failed on h4." {
		t.Fatalf("held row with a failed push = %+v, want the failure and not Held", vs)
	}
}
