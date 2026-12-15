package admin_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/handler/admin"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

func addrHas(t *testing.T, what, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%s lacks %q in\n%s", what, w, body)
		}
	}
}

func addrLacks(t *testing.T, what, body string, bad ...string) {
	t.Helper()
	for _, w := range bad {
		if strings.Contains(body, w) {
			t.Errorf("%s has %q", what, w)
		}
	}
}

func setIP(t *testing.T, s *webtest.Site, id, ip string) {
	t.Helper()
	n, err := s.Store.Nodes.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	n.PublicIP = ip
	if err := s.Store.Nodes.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
}

func seedProblem(t *testing.T, s *webtest.Site, key, sev, msg string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"severity": sev, "message": msg, "since": time.Now().UTC()})
	if err := s.Store.Settings.Set(t.Context(), "problem."+key, string(b)); err != nil {
		t.Fatal(err)
	}
}

func seedChanges(t *testing.T, s *webtest.Site, cs ...map[string]any) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"changes": cs})
	if err := s.Store.Settings.Set(t.Context(), "address.moves", string(b)); err != nil {
		t.Fatal(err)
	}
}

// The Public address row at rest: found, fixed, not found yet. The form
// is behind Change and shows the address only for Fixed.
func TestAdminNodeAddressRow(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.Worker(t, "h4", "fp")
	tab := func() string {
		rec := s.As(t, root, "GET", "/-/admin/nodes/"+id+"?tab=network", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("network tab = %d", rec.Code)
		}
		return rec.Body.String()
	}
	n, err := s.Store.Nodes.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	n.FoundIP, n.FoundAt = "109.158.123.183", &at
	if err := s.Store.Nodes.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	body := tab()
	addrHas(t, "automatic row", body, "Automatic, 109.158.123.183", "since 12-12", ">Change</span>",
		`<show-when field="address_mode" equals="fixed" hidden`, `name="address_mode" value="automatic" checked`, "node-address-box")
	addrLacks(t, "automatic row", body, `value="198.`)

	n.PublicIP = "198.51.100.7"
	if err := s.Store.Nodes.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	body = tab()
	addrHas(t, "fixed row", body, "Fixed, 198.51.100.7", `name="address_mode" value="fixed" checked`, `value="198.51.100.7"`)
	addrLacks(t, "fixed row", body, "found, since")

	// only an admin reaches any of it
	user := s.Session(t, s.User(t, "u@x.test", false))
	for _, c := range [][2]string{{"GET", "/-/admin/nodes/" + id + "/address-plan"}, {"POST", "/-/admin/nodes/" + id + "/keep-address"}, {"POST", "/-/admin/nodes/" + id + "/public-ip"}} {
		if rec := s.As(t, user, c[0], c[1], url.Values{}); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403", c[0], c[1], rec.Code)
		}
	}
}

// Fixed to Automatic asks first: the loading state names the plan's URL,
// the plan lists what stays and says what happens with nothing found, and
// only Switch to Automatic saves.
func TestAdminNodeSwitchToAutomatic(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.Worker(t, "h4", "fp")
	setIP(t, s, id, "198.51.100.7")
	base := "/-/admin/nodes/" + id
	rec := s.As(t, root, "POST", base+"/public-ip", url.Values{"address_mode": {"automatic"}})
	addrHas(t, "loading state", rec.Body.String(), `hx-get="`+base+`/address-plan"`, `hx-trigger="load"`, `aria-busy="true"`)
	if n, _ := s.Store.Nodes.Get(t.Context(), id); n.PublicIP == "" {
		t.Fatal("switched without asking")
	}
	rec = s.As(t, root, "GET", base+"/address-plan", nil)
	addrHas(t, "plan", rec.Body.String(), "Nothing is found yet. Records stay at 198.51.100.7 until an address is found.",
		`name="confirm" value="1"`, "Switch to Automatic", ">Cancel<")
	rec = s.As(t, root, "POST", base+"/public-ip", url.Values{"address_mode": {"automatic"}, "confirm": {"1"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("switch = %d", rec.Code)
	}
	if n, _ := s.Store.Nodes.Get(t.Context(), id); n.PublicIP != "" {
		t.Errorf("still fixed: %q", n.PublicIP)
	}
	// Fixed with no address is refused, not turned into Automatic
	rec = s.As(t, root, "POST", base+"/public-ip", url.Values{"address_mode": {"fixed"}, "public_ip": {""}})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("fixed without address = %d", rec.Code)
	}
	addrHas(t, "refused", rec.Body.String(), `<details class="group text-sm" open`)
}

// The typed hint has two actions; a critical one is the problem it is.
func TestAdminNodeTypedHint(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.Worker(t, "h4", "fp")
	setIP(t, s, id, "198.51.100.7")
	base := "/-/admin/nodes/" + id
	seedProblem(t, s, "address.typed."+id, service.SevInfo, "h4's address is typed in. Switch to Automatic so stackr follows changes.")
	body := s.As(t, root, "GET", base+"?tab=network", nil).Body.String()
	addrHas(t, "hint", body, "is typed in", "Switch to Automatic", "Keep typed address", `hx-post="`+base+`/keep-address"`)
	rec := s.As(t, root, "POST", base+"/keep-address", url.Values{})
	if rec.Code != http.StatusOK {
		t.Fatalf("keep = %d\n%s", rec.Code, rec.Body)
	}
	if _, ok, _ := s.Store.Settings.Get(t.Context(), "problem.address.typed."+id); ok {
		t.Error("keep left the hint open")
	}
	seedProblem(t, s, "address.typed."+id, service.SevCritical, "h4's typed address 198.51.100.7 is wrong: the internet sees 203.0.113.9.")
	body = s.As(t, root, "GET", base+"?tab=network", nil).Body.String()
	addrHas(t, "red", body, "is wrong: the internet sees 203.0.113.9", "text-rw-danger", "Switch to Automatic", "Keep typed address")
}

func twoChanges(id string) []map[string]any {
	now := time.Now().UTC()
	return []map[string]any{
		{"ID": "c1", "Old": "198.51.100.7", "New": "203.0.113.9", "At": now.Add(-48 * time.Hour), "Nodes": []string{id}, "Hold": "one_source",
			"Zones": []string{"acme.dev"}},
		{"ID": "c2", "Old": "192.0.2.1", "New": "198.51.100.7", "At": now.Add(-72 * time.Hour), "Nodes": []string{id}, "DoneAt": now.Add(-71 * time.Hour),
			"Done": []map[string]any{{"Zone": "acme.dev", "Old": "192.0.2.1", "New": "198.51.100.7",
				"Moved": []map[string]any{{"Name": "shop", "Type": "A"}, {"Name": "blog", "Type": "A", "Foreign": true}},
				"Left":  []map[string]any{{"Name": "old", "Type": "A"}}}},
			"Files": []string{"app.acme.dev A"}},
	}
}

// Address changes show only when there are some, newest first, with Move
// now on a held one only; the setting has its home in the same page.
func TestAdminDomainsAddressChanges(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.Worker(t, "h4", "fp")
	body := s.As(t, root, "GET", "/-/admin/domains", nil).Body.String()
	addrLacks(t, "no changes", body, "Address changes</", "Move now")
	addrHas(t, "setting", body, `name="address_lookup"`, `id="address-changes"`)

	seedChanges(t, s, twoChanges(id)...)
	body = s.As(t, root, "GET", "/-/admin/domains", nil).Body.String()
	addrHas(t, "changes", body, "Address changes", "Waits for you", "Done", "Move now", "also repoints records made outside stackr to 203.0.113.9",
		"Show records", "blog.acme.dev", "made outside stackr", "Not moved, outside what stackr manages", "app.acme.dev A is in a stack file: edit the stack file.",
		"Still to do: acme.dev", `/-/admin/address/c1/dismiss`, `/-/admin/address/c1/move`, `/-/admin/address/c2/dismiss`)
	addrLacks(t, "changes", body, `/-/admin/address/c2/move`)
	// an open change asks before it is abandoned; a finished one does not
	addrHas(t, "dismiss", body, "Records that have not moved stay at 198.51.100.7.")
	if strings.Count(body, "Records that have not moved stay at") != 1 {
		t.Error("the finished change asks too")
	}
	if strings.Index(body, "/address/c1/dismiss") > strings.Index(body, "/address/c2/dismiss") {
		t.Error("oldest first")
	}

	user := s.Session(t, s.User(t, "u@x.test", false))
	if rec := s.As(t, user, "POST", "/-/admin/address/c1/move", url.Values{}); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin move = %d", rec.Code)
	}
	if rec := s.As(t, root, "POST", "/-/admin/address/c2/move", url.Values{}); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("move on a done change = %d, want 422", rec.Code)
	}
	rec := s.As(t, root, "POST", "/-/admin/address/c2/dismiss", url.Values{})
	if rec.Code != http.StatusOK {
		t.Fatalf("dismiss = %d", rec.Code)
	}
	addrLacks(t, "dismiss answer", rec.Body.String(), "/-/admin/address/c2/dismiss")
	body = s.As(t, root, "GET", "/-/admin/domains", nil).Body.String()
	addrLacks(t, "after dismiss", body, "/-/admin/address/c2/dismiss")
	addrHas(t, "after dismiss", body, "/-/admin/address/c1/dismiss")
	if rec := s.As(t, root, "POST", "/-/admin/address/c1/move", url.Values{}); rec.Code != http.StatusOK {
		t.Errorf("move now = %d", rec.Code)
	}
}

// Info notices sit on Overview in a neutral list, count nowhere and never
// colour the banner; a typed hint has Keep, a change Dismiss.
func TestAdminOverviewNotices(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.Worker(t, "h4", "fp")
	setIP(t, s, id, "198.51.100.7")
	seedChanges(t, s, twoChanges(id)[1])
	seedProblem(t, s, "address.changed.c2", service.SevInfo, "Address changed from 192.0.2.1 to 198.51.100.7. 2 records moved.")
	seedProblem(t, s, "address.typed."+id, service.SevInfo, "h4's address is typed in. Switch to Automatic so stackr follows changes.")
	body := s.As(t, root, "GET", "/-/admin/overview", nil).Body.String()
	addrHas(t, "overview", body, "Notices", "Address changed from 192.0.2.1", "is typed in",
		`/-/admin/address/c2/dismiss?from=overview`, `/-/admin/address/keep/`+id+`?from=overview`, ">Keep</button>")
	addrLacks(t, "overview", body, `id="problems"`)
	rec := s.As(t, root, "POST", "/-/admin/address/c2/dismiss?from=overview", url.Values{})
	addrHas(t, "dismissed", rec.Body.String(), `id="tab-overview"`)

	b := admin.Badges([]service.Problem{{Key: "address.changed.c2", Severity: service.SevInfo, Link: "/-/admin/domains"}})
	if len(b) != 0 {
		t.Errorf("a notice is counted: %+v", b)
	}
}

// A notice is gone in the answer to its own Dismiss.
func TestAdminOverviewDismissAnswer(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.Worker(t, "h4", "fp")
	seedChanges(t, s, twoChanges(id)[1])
	seedProblem(t, s, "address.changed.c2", service.SevInfo, "Address changed from 192.0.2.1 to 198.51.100.7. 2 records moved.")
	rec := s.As(t, root, "POST", "/-/admin/address/c2/dismiss?from=overview", url.Values{})
	addrLacks(t, "dismiss answer", rec.Body.String(), "Address changed from 192.0.2.1", "Notices")
}

// A refused address shows at its field, not in a banner, and Saved lands by
// the Change form, after the hint's buttons.
func TestAdminNodeAddressRefusalAndNote(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	id := s.Worker(t, "h4", "fp")
	setIP(t, s, id, "198.51.100.7")
	base := "/-/admin/nodes/" + id
	seedProblem(t, s, "address.typed."+id, service.SevInfo, "h4's address is typed in.")
	rec := s.As(t, root, "POST", base+"/public-ip", url.Values{"address_mode": {"fixed"}, "public_ip": {"nope"}})
	body := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad address = %d", rec.Code)
	}
	addrHas(t, "refusal", body, `id="error-public_ip" data-has-error="true"`, "Enter a public IPv4 or IPv6 address.", `aria-describedby="error-public_ip"`, `value="nope"`)
	if strings.Count(body, "Enter a public IPv4 or IPv6 address.") != 1 {
		t.Error("the refusal shows twice (banner too)")
	}
	rec = s.As(t, root, "POST", base+"/public-ip", url.Values{"address_mode": {"fixed"}, "public_ip": {"198.51.100.8"}})
	body = rec.Body.String()
	at, sw := strings.Index(body, "Saved."), strings.Index(body, "Keep typed address")
	if at < 0 || sw < 0 || at < sw {
		t.Errorf("Saved. at %d, hint buttons at %d: the note is not by the Change form", at, sw)
	}
	addrHas(t, "cancel", body, `<span class="hidden group-open:inline">Cancel</span>`)
}
