package domain_test

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// One value Caddy would refuse to load must not reach a save, and a stored
// one must not reach the config: its row is held (or has no route when no
// matcher can name it), the others are served, and a problem names it.
func TestValuesCaddyRefusesAreRefusedOnSave(t *testing.T) {
	l, _, web, _ := setup(t)
	for _, c := range []struct {
		name  string
		s     domain.Spec
		field string
	}{
		{"bad punycode", domain.Spec{Host: "xn--99999999999.example.com", Port: 80}, "host"},
		{"short punycode", domain.Spec{Host: "xn--z.example.net", Port: 80}, "host"},
		{"timeout", domain.Spec{Host: "a.example.com", Port: 80, Extras: domain.Extras{Timeouts: &domain.Timeouts{Read: 99999999999}}}, "proxy.timeouts"},
		{"body", domain.Spec{Host: "a.example.com", Port: 80, Extras: domain.Extras{MaxBodyMB: 1 << 40}}, "proxy.max_body_mb"},
		{"raw without a handler name", domain.Spec{Host: "a.example.com", Port: 80, RawCaddy: `{"handle":[{"body":"x"}]}`}, "raw_caddy"},
		{"raw with handle not a list", domain.Spec{Host: "a.example.com", Port: 80, RawCaddy: `{"handle":"x"}`}, "raw_caddy"},
	} {
		_, err := l.Attach(ctx, web, c.s, false, nil)
		if inv, ok := errs.IsInvalid(err); !ok || inv.Field != c.field {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if _, err := l.Attach(ctx, web, domain.Spec{Host: "xn--80ak6aa92e.example.com", Port: 80, HTTPS: no()}, false, nil); err != nil {
		t.Errorf("a valid punycode name: %v", err)
	}
}

func TestStoredValuesCaddyRefusesAreHeld(t *testing.T) {
	timeout := okRow("t.example.com", "")
	timeout.ProxyJSON = `{"timeouts":{"read":99999999999}}`
	raw := okRow("r.example.com", "")
	raw.ProxyJSON, raw.RawCaddy = "", `{"handle":[{"body":"x"}]}`
	port := okRow("p.example.com", "")
	port.ContainerPort = 70000
	for _, c := range []struct {
		name string
		row  store.Domain
		hp   string
		host string
		want string // what the row's host answers
	}{
		{"punycode", okRow("xn--99999999999.example.com", ""), "", "xn--99999999999.example.com", "404"},
		{"punycode wildcard", okRow("*.xn--z.example.net", ""), "", "a.xn--z.example.net", "404"},
		{"timeout", timeout, "", "t.example.com", "503"},
		{"raw without handler name", raw, "", "r.example.com", "503"},
		{"port", port, "", "p.example.com", "503"},
		{"health path", okRow("h.example.com", ""), "/%zz", "h.example.com", "503"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var seen []domain.Held
			in := install
			in.OnTile = func(_ string, err error) { seen = append(seen, domain.HeldRows(err)...) }
			tl := mkTile(cause{name: "ok"}, "t1", "app1", c.row, okRow("ok.example.com", ""))
			tl.HealthPath = c.hp
			cfg, err := domain.Build(in, []domain.TileRoute{tl}, nil, expand)
			must(t, err)
			if strings.Contains(string(cfg), "xn--") {
				t.Error("a matcher names the bad host")
			}
			for _, l := range []string{"http", "https"} {
				rs := routesOf(t, cfg, l)
				if got := answer(t, rs, req{c.host, "/", "GET"}); got != c.want {
					t.Errorf("%s %s: %s, want %s", l, c.host, got, c.want)
				}
				if c.hp == "" {
					if got := answer(t, rs, req{"ok.example.com", "/", "GET"}); got != app1 {
						t.Errorf("%s the other row: %s", l, got)
					}
				}
			}
			if len(seen) == 0 {
				t.Error("no problem names the row")
			}
		})
	}
}

// A stored row with values past the new save limits but inside what Caddy
// takes (a timeout of 100000 s, a body limit of a million GB) keeps serving:
// only what Caddy itself refuses holds a row.
func TestStoredBigValuesStillServe(t *testing.T) {
	for json, want := range map[string]string{
		`{"timeouts":{"dial":100000,"read":100000,"write":100000},"max_body_mb":1073741824}`: app1,
		`{"timeouts":{"dial":99999999999}}`:                                                  "503",
	} {
		d := okRow("big.example.com", "")
		d.ProxyJSON = json
		rs, problems := buildPaths(t, "http", d)
		got := strings.TrimPrefix(answer(t, rs, req{"big.example.com", "/", "GET"}), "login>") // the body limit is a handler before the proxy
		if got != want || (want == "503") != (len(problems) == 1) {
			t.Errorf("%s: %s %v", json, got, problems)
		}
	}
}

// A closed or private host Caddy cannot read does not reach the config: one
// bad name must not fail the load of every site.
func TestUnreadableClosedHostsStayOut(t *testing.T) {
	in := install
	in.Managed = []string{"example.com"}
	in.ClosedHosts = []string{"xn--99999999999.example.com", "blocked.example.com"}
	in.PrivateHosts = []string{"xn--z.example.net"}
	cfg, err := domain.Build(in, []domain.TileRoute{mkTile(cause{name: "ok"}, "t1", "app1", okRow("ok.example.com", ""))}, nil, expand)
	must(t, err)
	if strings.Contains(string(cfg), "xn--") || !strings.Contains(string(cfg), "blocked.example.com") {
		t.Errorf("config: %s", cfg)
	}
}
