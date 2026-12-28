package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// panel_domain is stored in the form it was checked in: a pasted URL, a
// host:port or a trailing dot would match no request at the proxy. A
// wildcard, localhost and a bare address are refused.
func TestPanelDomainStoredClean(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	for in, want := range map[string]string{
		"https://New.Example.com": "new.example.com",
		"new.example.com:443":     "new.example.com",
		"new.example.com.":        "new.example.com",
	} {
		must(t, w.orch.SetSetting(ctx, "panel_domain", in))
		if got, _ := w.orch.Setting(ctx, "panel_domain"); got != want {
			t.Errorf("panel_domain %q stored as %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"*.example.com", "localhost", "10.0.0.1"} {
		err := w.orch.SetSetting(ctx, "panel_domain", bad)
		if _, ok := errs.IsInvalid(err); !ok {
			t.Errorf("panel_domain %q = %v, want Invalid", bad, err)
		}
	}
	if got, _ := w.orch.Setting(ctx, "panel_domain"); got != "new.example.com" {
		t.Errorf("panel_domain = %q after the refusals", got)
	}
	must(t, w.orch.SetSetting(ctx, "panel_domain", ""))
}

// root_domain and panel_domain in one save: the panel may not land on a
// host the root rename creates, and the refusal writes neither.
func TestSetSettingsRootAndPanelTogether(t *testing.T) {
	t.Parallel()
	w := newRenameWorld(t)
	ctx := context.Background()
	must(t, w.orch.SetSetting(ctx, "root_domain", "example.com"))
	for range 10 { // the old code wrote in map order
		err := w.orch.SetSettings(ctx, map[string]string{"root_domain": "new.io", "panel_domain": "api.shop.acme.new.io"})
		if !isConflictErr(err) {
			t.Fatalf("panel on a renamed tile host = %v, want Conflict", err)
		}
		if r, _ := w.orch.Setting(ctx, "root_domain"); r != "example.com" {
			t.Fatalf("root_domain = %q after a refused save", r)
		}
		if p, _ := w.orch.Setting(ctx, "panel_domain"); p != "" {
			t.Fatalf("panel_domain = %q after a refused save", p)
		}
	}
	// a panel that does not collide lands with the root
	must(t, w.orch.SetSettings(ctx, map[string]string{"root_domain": "new.io", "panel_domain": "panel.new.io"}))
	if r, _ := w.orch.Setting(ctx, "root_domain"); r != "new.io" {
		t.Errorf("root_domain = %q", r)
	}
	if p, _ := w.orch.Setting(ctx, "panel_domain"); p != "panel.new.io" {
		t.Errorf("panel_domain = %q", p)
	}
}

func isConflictErr(err error) bool { _, ok := errs.IsConflict(err); return ok }

// newPickyWorld is a world whose proxy refuses any config holding BADROUTE,
// as Caddy refuses a route it cannot load.
func newPickyWorld(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	w := &world{fake: dockerfake.New()}
	orch, err := New(
		Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(w.fake),
		WithVIP(vipStub{}),
		WithProxy(func(_ context.Context, cfg json.RawMessage) error {
			if strings.Contains(string(cfg), "BADROUTE") {
				return errors.New("caddy: cannot load")
			}
			return nil
		}),
	)
	must(t, err)
	t.Cleanup(func() { _ = orch.Close() })
	w.orch = orch
	return w
}

func customRoute(host string) string {
	return `[{"match":[{"host":["` + host + `"]}],"handle":[{"handler":"static_response","body":"hi"}]}]`
}

// Two saves of proxy_custom at once, one Caddy cannot load: the take-back of
// the bad one must not undo the good one.
func TestProxyCustomTakeBackRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newPickyWorld(t) // one world: a new one costs ~2s
	for i := range 40 {
		must(t, w.orch.SetSetting(ctx, "proxy_custom", customRoute("old.example.com")))
		good := customRoute("good.example.com")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = w.orch.SetSetting(ctx, "proxy_custom", customRoute("BADROUTE.example.com"))
		}()
		go func() { defer wg.Done(); _ = w.orch.SetSetting(ctx, "proxy_custom", good) }()
		wg.Wait()
		if got, _ := w.orch.Setting(ctx, "proxy_custom"); got != good {
			t.Fatalf("round %d: proxy_custom = %s, want the good save to survive", i, got)
		}
	}
}

// A share row for an org slugged "all" grants that one org; only the
// Field "share" row turns share-all on.
func TestApplySharesFieldNotValue(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	conn := uuid.NewString()
	must(t, w.st.Connectors.Create(ctx, store.Connector{
		ID: conn, Kind: "github", Name: "gh", Host: "github.com", Capabilities: store.StringList{"git"},
		Settings: `{"app":{"id":2,"slug":"stackr-gh","webhook_secret":"s"}}`, CreatedAt: time.Now(),
	}))
	allOrg := uuid.NewString()
	must(t, w.st.Orgs.Create(ctx, store.Org{ID: allOrg, Name: "all", Slug: "all", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}))
	live := serverconfig.Live{Connectors: []serverconfig.ConnectorLive{{Connector: store.Connector{ID: conn, Name: "gh"}}}}
	wk := &serverWalk{o: w.orch, ctx: ctx, live: live, log: io.Discard, orgIDs: map[string]string{"all": allOrg}}

	later, err := wk.applyShares([]serverconfig.Change{{Kind: "connector-share", Tile: "gh", Field: "org", New: "all"}})
	must(t, err)
	c, err := w.orch.conns.Server(ctx, conn)
	must(t, err)
	if len(later) != 0 || c.ShareAll {
		t.Fatalf("org row named all: later = %v, share_all = %v; want that one org shared", later, c.ShareAll)
	}
	if got, _ := w.orch.conns.SharedOrgs(ctx, conn); len(got) != 1 || got[0] != allOrg {
		t.Errorf("shared orgs = %v, want [%s]", got, allOrg)
	}
	_, err = wk.applyShares([]serverconfig.Change{{Kind: "connector-share", Tile: "gh", Field: "share", New: "all"}})
	must(t, err)
	if c, _ = w.orch.conns.Server(ctx, conn); !c.ShareAll {
		t.Error("the share-all row did not turn share-all on")
	}
}

// The node shell switch writes one log row per real change, from the panel
// or a server file. Turning it on never happens without its row; turning it
// off still works when the row cannot be written.
func TestNodeShellSettingWritesOneRow(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := WithPassword(WithActor(context.Background(), adm.User.ID, ""), adminPW)
	setting := func() []SecurityEvent { return events(t, w, securitylog.NodeShellSetting) }

	must(t, w.orch.SetSetting(ctx, "node_shell", "true"))
	must(t, w.orch.SetSetting(ctx, "node_shell", "true")) // same value: no row
	if es := setting(); len(es) != 1 || es[0].Detail != "on, panel" || es[0].TargetKind != "server" || es[0].TargetID != "server" {
		t.Fatalf("setting rows = %+v", es)
	}

	must(t, w.orch.SetSetting(withServerFile(ctx), "node_shell", "false"))
	if es := setting(); len(es) != 2 || es[0].Detail != "off, server file" {
		t.Errorf("setting rows = %+v", es)
	}

	// a switch on with no row: refused, and the switch stays off
	breakAudit(t, w)
	if err := w.orch.SetSetting(ctx, "node_shell", "true"); err == nil {
		t.Fatal("switched on with no log row")
	}
	if v, _ := w.orch.settings.Get(ctx, "node_shell"); v != "false" {
		t.Errorf("node_shell = %q, want false", v)
	}
}

// Switching off goes through with no log row: the failure is logged, not returned.
func TestNodeShellOffSurvivesFailedRow(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := WithPassword(WithActor(context.Background(), adm.User.ID, ""), adminPW)
	must(t, w.orch.SetSetting(ctx, "node_shell", "true"))
	breakAudit(t, w)
	must(t, w.orch.SetSetting(ctx, "node_shell", "false"))
	if v, _ := w.orch.settings.Get(ctx, "node_shell"); v != "false" {
		t.Errorf("node_shell = %q, want false", v)
	}
}

// Switching the node shell on from off needs the admin's password from the
// panel. A server file and an API key are refused, no actor is refused, and
// off stays free, by key or file. A refused save writes nothing, not even its
// other keys.
func TestNodeShellOnNeedsPassword(t *testing.T) {
	t.Parallel()
	bg := context.Background()
	panelOn := func(t *testing.T, w *world, adm *Principal) {
		t.Helper()
		must(t, w.orch.SetSetting(WithPassword(WithActor(bg, adm.User.ID, ""), adminPW), "node_shell", "true"))
	}
	cases := []struct {
		name   string
		before func(t *testing.T, w *world, adm *Principal)
		ctx    func(adm *Principal) context.Context
		value  string
		field  string // the refused field; "" = the save goes through
		stored string
		prompt int // password.refused rows
		on     int // node.shell_setting rows
	}{
		{name: "api key refused", ctx: func(adm *Principal) context.Context {
			return WithPassword(WithActor(bg, adm.User.ID, "k-1"), adminPW)
		}, value: "true", field: "node_shell", stored: "false"},
		{name: "no actor refused", ctx: func(*Principal) context.Context {
			return WithPassword(bg, adminPW)
		}, value: "true", stored: "false"},
		{name: "no password asked", ctx: func(adm *Principal) context.Context {
			return WithActor(bg, adm.User.ID, "")
		}, value: "true", field: "password", stored: "false"},
		{name: "empty password, no try counted", ctx: func(adm *Principal) context.Context {
			return WithPassword(WithActor(bg, adm.User.ID, ""), "")
		}, value: "true", field: "password", stored: "false"},
		{name: "wrong password, one row", ctx: func(adm *Principal) context.Context {
			return WithPassword(WithActor(bg, adm.User.ID, ""), "nope")
		}, value: "true", field: "password", stored: "false", prompt: 1},
		{name: "right password", ctx: func(adm *Principal) context.Context {
			return WithPassword(WithActor(bg, adm.User.ID, ""), adminPW)
		}, value: "true", stored: "true", on: 1},
		{name: "server file refused", ctx: func(adm *Principal) context.Context {
			return withServerFile(WithActor(bg, adm.User.ID, "k-1"))
		}, value: "true", field: "node_shell", stored: "false"},
		{name: "server file off stays free", before: panelOn, ctx: func(adm *Principal) context.Context {
			return withServerFile(WithActor(bg, adm.User.ID, "k-1"))
		}, value: "false", stored: "false", on: 2},
		{name: "off stays free", before: panelOn, ctx: func(adm *Principal) context.Context {
			return WithActor(bg, adm.User.ID, "")
		}, value: "false", stored: "false", on: 2},
		{name: "already on stays free", before: panelOn, ctx: func(adm *Principal) context.Context {
			return WithActor(bg, adm.User.ID, "")
		}, value: "true", stored: "true", on: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, adm := secWorld(t)
			if c.before != nil {
				c.before(t, w, adm)
			}
			err := w.orch.SetSetting(c.ctx(adm), "node_shell", c.value)
			refused := c.value == "true" && c.stored == "false"
			switch {
			case !refused && err != nil:
				t.Fatalf("save refused: %v", err)
			case refused && err == nil:
				t.Fatal("switched on with no refusal")
			case refused && c.field != "":
				if bad, ok := errs.IsInvalid(err); !ok || bad.Field != c.field {
					t.Fatalf("err = %v, want an Invalid on %s", err, c.field)
				}
			}
			if v, _ := w.orch.settings.Get(bg, "node_shell"); v != c.stored {
				t.Errorf("node_shell = %q, want %q", v, c.stored)
			}
			if n := len(events(t, w, securitylog.PasswordRefused)); n != c.prompt {
				t.Errorf("password.refused rows = %d, want %d", n, c.prompt)
			}
			if n := len(events(t, w, securitylog.NodeShellSetting)); n != c.on {
				t.Errorf("node.shell_setting rows = %d, want %d", n, c.on)
			}
		})
	}
}

// Two keys in one save: the node shell refusal stops the other key too.
func TestNodeShellRefusalWritesNoOtherKey(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	bg := context.Background()
	ctx := WithActor(bg, adm.User.ID, "")
	before, err := w.orch.settings.Get(bg, "cleanup_enabled")
	must(t, err)
	other := map[string]string{"true": "false", "false": "true"}[before]
	err = w.orch.SetSettings(ctx, map[string]string{"node_shell": "true", "cleanup_enabled": other})
	if bad, ok := errs.IsInvalid(err); !ok || bad.Field != "password" {
		t.Fatalf("err = %v, want the password ask", err)
	}
	if v, _ := w.orch.settings.Get(bg, "cleanup_enabled"); v != before {
		t.Errorf("cleanup_enabled = %q, want %q: a refused save wrote a key", v, before)
	}
}
