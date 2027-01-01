package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// tsModal is a site whose bundled Tailscale image is at digest b with
// Tailscale picked and connected, the install still at digest a: an update is
// available. do is an admin; base is the connection's routes.
func tsModal(t *testing.T) (*webtest.Site, func(method, path string, form url.Values) (int, string), string) {
	t.Helper()
	s, do, base, _ := tsModalX(t)
	return s, do, base
}

// tsModalX is tsModal and the fake registry, for a test that holds a copy.
func tsModalX(t *testing.T) (s *webtest.Site, do func(method, path string, form url.Values) (int, string), base string, x *servicetest.Connectors) {
	t.Helper()
	mf := legacyTSManifest(t)
	// the test's connector runs the example kind, which needs a token
	mf = []byte(strings.Replace(string(mf), "    fields:\n", "    fields:\n      - name: token\n        label: Token\n        type: secret\n        required: true\n", 1))
	s = webtest.NewWith(t, nil, func(c *service.Config) { c.TailscaleImage = tsRef + "@" + servicetest.Digest("b") })
	x = s.Connectors(t)
	x.Release(tsRef, servicetest.Digest("a"), mf)
	x.Release(tsRef, servicetest.Digest("b"), mf)
	root := s.Session(t, s.User(t, "root@x.test", true))
	do = func(method, path string, form url.Values) (int, string) {
		rec := s.As(t, root, method, path, form)
		return rec.Code, rec.Body.String()
	}
	if code, body := tsPick(t, do); code != http.StatusOK {
		t.Fatalf("pick: %d %s", code, body)
	}
	ctx := context.Background()
	rows, err := s.Store.ConnectorInstalls.ListAll(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("installs: %v %v", rows, err)
	}
	in := rows[0]
	in.Digest = servicetest.Digest("a")
	if err := s.Store.ConnectorInstalls.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	add, err := s.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: service.ConnectorKindName(in.ID), Values: map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "secret", "token": "t"}})
	if err != nil {
		t.Fatal(err)
	}
	// the real connection is named for its kind
	if _, err := s.Orch.RenameConnectorAt(ctx, nil, add.Connector.ID, "Tailscale"); err != nil {
		t.Fatal(err)
	}
	// the connector's first report ends the hold after the add (no update before it)
	time.Sleep(2 * time.Millisecond)
	tsModalConnector(t, s, http.MethodPost, "/v1/status", []byte(`{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true,"device_name":"stackr"}`))
	return s, do, "/-/admin/connectors/" + add.Connector.ID, x
}

func tsModalConnector(t *testing.T, s *webtest.Site, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	rows, err := s.Store.ConnectorInstalls.ListAll(t.Context())
	must(t, err)
	if len(rows) != 1 {
		t.Fatalf("connector installs = %d, want 1", len(rows))
	}
	in := rows[0]
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = "172.20.0.5:4000"
	req.Header.Set("Authorization", "Bearer "+in.Token)
	req = req.WithContext(service.WithConnectorNetwork(service.WithConnectorNode(req.Context(), in.NodeID), in.ID))
	rec := httptest.NewRecorder()
	s.Orch.ConnectorAPI().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("connector %s %s = %d %s", method, path, rec.Code, rec.Body)
	}
	return rec
}

func reportPanelPreflight(t *testing.T, s *webtest.Site, host string) {
	t.Helper()
	rec := tsModalConnector(t, s, http.MethodGet, "/v1/addresses", nil)
	var inventory service.ConnectorInventory
	must(t, json.Unmarshal(rec.Body.Bytes(), &inventory))
	probe := inventory.PanelPreflight
	if inventory.Panel != nil || probe == nil || probe.Host != host || probe.Path == "" || probe.Listener == "" {
		t.Fatalf("missing private HTTPS check for %s in the public panel inventory", host)
	}
	body, err := json.Marshal(map[string]any{
		"phase": "joined", "tailnet_ip": "100.64.0.7", "device_id": "test-device",
		"listener_ok": true, "panel_preflight": probe,
	})
	must(t, err)
	tsModalConnector(t, s, http.MethodPost, "/v1/status", body)
}

// The Tailscale dialog says an update is available and applies the bundled
// version with no review; the line is gone after, and nothing says "Tailscale
// Tailscale".
func TestAdminTailscaleModalUpdate(t *testing.T) {
	s, do, base := tsModal(t)
	_, dlg := do("GET", base+"/settings", nil)
	review := tsReviewPath(t, s, base)
	tsHas(t, dlg, "Update available", ">Update</button>", `hx-get="`+review+`"`, `name="panel_tailscale"`, "Panel access", `sse-connect="`+base+`/tailscale/live?was=`)
	tsLacks(t, dlg, "Tailscale <span", "Tailscale Tailscale", `/tailscale/update"`)

	code, body := tsUpdate(t, s, do, base)
	if code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	tsLacks(t, body, "Update available", "alert")
	_, dlg = do("GET", base+"/settings", nil)
	tsLacks(t, dlg, "Update available")

	// nothing is on offer any more: the update dialog asks for an image, as before
	code, body = do("GET", "/-/admin/connectors/installs/"+tsInstall(t, s, base)+"/update/review", nil)
	if code != http.StatusOK || !strings.Contains(body, "Step 1 of 3: Image") {
		t.Errorf("update with nothing on offer = %d %s", code, body)
	}
}

// The switch saves panel_tailscale the way the Domains tab does, so the same
// value shows in both; it is off the dialog once nothing is connected.
func TestAdminTailscaleModalSwitch(t *testing.T) {
	s, do, base := tsModal(t)
	ctx := context.Background()
	if code, body := do("POST", base+"/tailscale/panel", url.Values{"panel_tailscale": {"true"}}); code != http.StatusUnprocessableEntity {
		t.Fatalf("unverified switch = %d %s", code, body)
	}
	must(t, s.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	_, dlg := do("GET", base+"/tailscale", nil)
	tsHas(t, dlg, `<option value="true" selected>`)
	_, dom := do("GET", "/-/admin/domains", nil)
	tsHas(t, dom, `name="panel_tailscale"`, `<option value="true" selected>`)
	if code, _ := do("POST", base+"/tailscale/panel", url.Values{}); code != http.StatusUnprocessableEntity {
		t.Fatalf("missing access mode returned %d", code)
	}
	if v, _ := s.Orch.Setting(ctx, "panel_tailscale"); v != "true" {
		t.Fatalf("the missing choice set panel_tailscale = %q", v)
	}
}

// The Tailscale row in the list shows the badge and an Update button only
// while an update is available; the button posts to the dialog's update route
// and answers with the row.
func TestAdminTailscaleRowUpdate(t *testing.T) {
	s, do, base := tsModal(t)
	review := tsReviewPath(t, s, base)
	_, list := do("GET", "/-/admin/connectors", nil)
	tsHas(t, list, "Update available", `hx-get="`+review+`"`, ">Update</button>")

	code, body := tsUpdate(t, s, do, base)
	if code != http.StatusOK {
		t.Fatalf("update: %d %s", code, body)
	}
	tsLacks(t, body, "Update available", "alert")
	_, list = do("GET", "/-/admin/connectors", nil)
	tsLacks(t, list, "Update available", "/update/review")

	// nothing is on offer any more: the update dialog asks for an image, as before
	code, body = do("GET", "/-/admin/connectors/installs/"+tsInstall(t, s, base)+"/update/review", nil)
	if code != http.StatusOK || !strings.Contains(body, "Step 1 of 3: Image") {
		t.Errorf("update with nothing on offer = %d %s", code, body)
	}
}

// While the update runs, every draw (list row, dialog lines, Waiting) shows
// Updating and none offers the update again; the end shows no badge.
func TestAdminTailscaleUpdatingRerender(t *testing.T) {
	s, do, base, x := tsModalX(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x.OnCopy(func() {
		once.Do(func() { close(started) })
		<-release
	})
	done := make(chan int, 1)
	go func() {
		code, body := tsUpdate(t, s, do, base)
		if code != http.StatusOK {
			t.Log(code, body)
		}
		done <- code
	}()
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("update never reached the connector")
	}
	_, list := do("GET", "/-/admin/connectors", nil)
	tsHas(t, list, "Updating")
	tsLacks(t, list, "Update available", "/update/review")
	_, lines := do("GET", base+"/tailscale", nil)
	tsHas(t, lines, "Updating")
	tsLacks(t, lines, "Update available", "/update/review")
	if code, body := tsUpdate(t, s, do, base); code != http.StatusUnprocessableEntity || !strings.Contains(body, "already updating") {
		t.Errorf("second click = %d %s", code, body)
	}
	// the dialog's status chip follows the same busy state, not a green Working
	_, conn := do("GET", base+"/settings", nil)
	tsHas(t, conn, "Updating")
	tsLacks(t, conn, "Working, checked")
	_, w := do("GET", "/-/waiting", nil)
	tsHas(t, w, "Tailscale connector updating")
	tsLacks(t, w, "update available")
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("update = %d", code)
	}
	// the job outlives the install move: Updating holds until the new device reports
	for range 200 {
		if st, _ := s.Orch.TailscaleUpdateState(context.Background()); !st.Available {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, list = do("GET", "/-/admin/connectors", nil)
	tsHas(t, list, "Updating")
	tsLacks(t, list, "Update available", ">connected<")
}

// A Rename refused for an empty or a long name says why under the Rename field.
func TestAdminConnectorRenameErrorsShowByTheField(t *testing.T) {
	_, do, base := tsModal(t)
	for form, want := range map[string]string{"": "A connector needs a name.", strings.Repeat("x", 65): "at most 64 characters"} {
		code, body := do("POST", base+"/rename", url.Values{"name": {form}})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("rename %q = %d", form, code)
		}
		tsHas(t, body, want)
	}
}

// The answer to a Domains save starts the tab's stream again from the line it drew: a line that
// came and went before the stream's first read would otherwise stay on that tab until a reload.
func TestAdminDomainsSaveRestartsItsStream(t *testing.T) {
	s, do, _ := tsModal(t)
	const host = "panel.example.org"
	const action = "/-/admin/settings/domains"
	code, body := do(http.MethodPost, action, url.Values{"panel_domain": {host}, "panel_tailscale": {"true"}})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("combined save: %d", code)
	}
	tsHas(t, body, "Save the other domain and proxy changes before changing panel access.")
	if code, body := do(http.MethodPost, action, url.Values{"panel_domain": {host}}); code != http.StatusOK {
		t.Fatalf("save panel hostname: %d %s", code, body)
	}
	reportPanelPreflight(t, s, host)
	code, body = do(http.MethodPost, action, url.Values{"panel_tailscale": {"true"}})
	if code != http.StatusOK {
		t.Fatalf("save panel access: %d %s", code, body)
	}
	tsHas(t, body, `id="domains-live"`, `hx-swap-oob="true"`, `sse-connect="/-/admin/domains/live?was=`+stream.Mark(service.PanelHeldNote)+`"`)
	_, other := do("POST", "/-/admin/settings/cleanup", url.Values{})
	tsLacks(t, other, "domains-live")
}
