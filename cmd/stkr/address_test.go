package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// addrServer answers the address routes and records each request.
type addrServer struct {
	mu   sync.Mutex
	reqs []string
	plan string
}

func (s *addrServer) serve(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Method+" "+r.URL.Path+" "+string(b))
		s.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/admin/address-changes":
			_, _ = io.WriteString(w, `[{"id":"c1","old":"203.0.113.10","new":"203.0.113.20","hold":"","moved":21,"not_moved":0,"done_at":null},{"id":"c2","old":"203.0.113.10","new":"203.0.113.30","state":"done","dismissed":true,"moved":0,"not_moved":0,"done_at":null}]`)
		case strings.HasSuffix(r.URL.Path, "/address-plan"):
			_, _ = io.WriteString(w, s.plan)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
}

func (s *addrServer) saw(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.reqs {
		if strings.HasPrefix(r, prefix) {
			return true
		}
	}
	return false
}

const planWithRecords = `{"node":"home","typed":"203.0.113.10","found":"203.0.113.20",
 "zones":[{"zone":"acme.dev","records":[{"host":"shop.acme.dev","type":"A","foreign":true},{"host":"blog.acme.dev","type":"A","foreign":false}]}],
 "left":[{"host":"mx.acme.dev","type":"A","foreign":true}],"files":["app.acme.dev A (stackr.yml)"],"unread":[]}`

func TestServerAddressVerbs(t *testing.T) {
	s := &addrServer{}
	s.serve(t)
	code, out, errw := cli(t, "server", "address")
	if code != 0 || !strings.Contains(out, "c1") || !strings.Contains(out, "203.0.113.20") {
		t.Fatalf("list = %d %s %s", code, out, errw)
	}
	if !strings.Contains(out, "dismissed") { // not "done": nothing moved
		t.Fatalf("a dismissed change reads as done: %s", out)
	}
	if code, _, errw = cli(t, "server", "address", "move-now", "c1"); code != 0 || !s.saw("POST /api/v1/admin/address-changes/c1/move-now") {
		t.Fatalf("move-now = %d %s %v", code, errw, s.reqs)
	}
	if code, _, errw = cli(t, "server", "address", "dismiss", "c1"); code != 0 || !s.saw("POST /api/v1/admin/address-changes/c1/dismiss") {
		t.Fatalf("dismiss = %d %s %v", code, errw, s.reqs)
	}
	if code, _, errw = cli(t, "server", "address", "keep-typed", "home"); code != 0 || !s.saw("POST /api/v1/admin/nodes/home/keep-address") {
		t.Fatalf("keep-typed = %d %s %v", code, errw, s.reqs)
	}
}

func TestNodeSetAutomaticShowsThePlanAndAsks(t *testing.T) {
	s := &addrServer{plan: planWithRecords}
	s.serve(t)
	code, _, errw := cli(t, "node", "set", "home", "--public-ip", "")
	if code != 3 || !strings.Contains(errw, "Switch home to Automatic? 2 records pointing at 203.0.113.10 move to 203.0.113.20 once it answers from outside, or when you confirm it.") {
		t.Fatalf("without -y = %d %s", code, errw)
	}
	if s.saw("PUT") {
		t.Fatal("the node was switched without a yes")
	}
	code, out, errw := cli(t, "-y", "node", "set", "home", "--public-ip", "")
	if code != 0 || !s.saw("PUT /api/v1/admin/nodes/home/public-ip") {
		t.Fatalf("with -y = %d %s %v", code, errw, s.reqs)
	}
	for _, want := range []string{"moves  A shop.acme.dev (not made by stackr)  (acme.dev)", "moves  A blog.acme.dev  (acme.dev)", "stays  A mx.acme.dev", "stays  app.acme.dev A (stackr.yml)"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}
}

func TestNodeSetAutomaticWithNothingToMoveAsksNothing(t *testing.T) {
	s := &addrServer{plan: `{"node":"home","typed":"203.0.113.10","found":"203.0.113.20","zones":[],"left":[],"files":[],"unread":[]}`}
	s.serve(t)
	if code, _, errw := cli(t, "node", "set", "home", "--public-ip", ""); code != 0 || !s.saw("PUT") {
		t.Fatalf("= %d %s", code, errw)
	}
	// nothing typed: the node is Automatic already
	s2 := &addrServer{plan: `{"node":"home","typed":"","found":"","zones":[],"left":[],"files":[],"unread":[]}`}
	s2.serve(t)
	if code, _, errw := cli(t, "node", "set", "home", "--public-ip", ""); code != 0 || !s2.saw("PUT") {
		t.Fatalf("automatic = %d %s", code, errw)
	}
}

func TestNodeSetTypedAskForNoPlan(t *testing.T) {
	s := &addrServer{}
	s.serve(t)
	if code, _, errw := cli(t, "node", "set", "home", "--public-ip", "203.0.113.10"); code != 0 || s.saw("GET") {
		t.Fatalf("= %d %s %v", code, errw, s.reqs)
	}
}

func TestNodeShowPublicAddressRow(t *testing.T) {
	for in, want := range map[string]string{
		"automatic":       "automatic, 203.0.113.20 (found 203.0.113.20 on 15-12)",
		"fixed":           "fixed, 203.0.113.10 (the internet sees 203.0.113.20)",
		"automatic-plain": "automatic",
	} {
		n := map[string]any{"address_mode": "automatic", "public_ip": "", "found_ip": "203.0.113.20", "found_at": "2026-12-15T10:00:00Z", "effective_ip": "203.0.113.20"}
		switch in {
		case "fixed":
			n["address_mode"], n["public_ip"], n["effective_ip"] = "fixed", "203.0.113.10", "203.0.113.10"
		case "automatic-plain":
			n["found_ip"], n["found_at"], n["effective_ip"] = "", nil, ""
		}
		if got := publicAddressRow(n); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestSavedLineSaysWhereToWatch(t *testing.T) {
	for _, c := range []struct {
		ip   string
		out  map[string]any
		want string
	}{
		{"203.0.113.10", map[string]any{"address_records": "updating"}, "h4: Saved. DNS records are being updated, see: stkr node show h4"},
		{"", map[string]any{"address_records": "failed", "address_failed": "no key"}, "h4: Saved. The DNS records could not be updated, stackr tries again every 5 minutes, see: stkr node show h4"},
		{"203.0.113.10", map[string]any{}, "h4: Saved. DNS records point at 203.0.113.10"},
		// the typed word is no address, and nothing moves before one is found
		{"automatic", map[string]any{"address_mode": "automatic", "address_records": "updating"}, "h4: Saved. Automatic, stackr is looking for the address, see: stkr node show h4"},
		{"automatic", map[string]any{"address_mode": "automatic"}, "h4: Saved. Automatic, DNS records follow the address stackr finds"},
		{"", map[string]any{"address_mode": "automatic"}, "h4: Saved. Automatic, DNS records follow the address stackr finds"},
		{"off", map[string]any{"address_mode": "off"}, "h4: Saved. Off, stackr does not follow this node's address, site records use its own public address if it has one"},
		{"off", map[string]any{"address_mode": "off", "address_records": "updating"}, "h4: Saved. Off, stackr does not follow this node's address, site records use its own public address if it has one"},
	} {
		if got := savedLine("h4", c.ip, c.out); got != c.want {
			t.Errorf("savedLine = %q, want %q", got, c.want)
		}
	}
	if got := recordsRow(map[string]any{"address_records": "failed", "address_failed": "no key"}); got != "update failed: no key (stackr tries again every 5 minutes)" {
		t.Errorf("recordsRow = %q", got)
	}
}

func (s *addrServer) body(method string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.reqs {
		if strings.HasPrefix(r, method+" ") && strings.Contains(r, "public-ip") {
			return r
		}
	}
	return ""
}

func TestNodeSetWords(t *testing.T) {
	// off: no plan, the mode goes in the body
	s := &addrServer{}
	s.serve(t)
	if code, _, errw := cli(t, "node", "set", "home", "--public-ip", "off"); code != 0 || s.saw("GET") || !strings.Contains(s.body("PUT"), `"address_mode":"off"`) {
		t.Fatalf("off = %d %s %v", code, errw, s.reqs)
	}
	// automatic on a typed node that is not watched still shows the plan and asks
	notWatched := `{"node":"home","typed":"203.0.113.10","found":"","watched":false,"zones":[],"left":[{"host":"mx.acme.dev","type":"A","foreign":true}],"files":[],"unread":[]}`
	s = &addrServer{plan: notWatched}
	s.serve(t)
	code, _, errw := cli(t, "node", "set", "home", "--public-ip", "automatic")
	if code != 3 || !strings.Contains(errw, "Switch home to Automatic?") || s.saw("PUT") {
		t.Fatalf("automatic = %d %s %v", code, errw, s.reqs)
	}
	if code, _, errw = cli(t, "-y", "node", "set", "home", "--public-ip", "automatic"); code != 0 || !strings.Contains(s.body("PUT"), `"address_mode":"automatic"`) {
		t.Fatalf("automatic -y = %d %s %v", code, errw, s.reqs)
	}
	// "" on a node that is not watched leaves it Off: nothing to ask
	s = &addrServer{plan: notWatched}
	s.serve(t)
	if code, _, errw := cli(t, "node", "set", "home", "--public-ip", ""); code != 0 || !strings.Contains(s.body("PUT"), `"public_ip":""`) || strings.Contains(s.body("PUT"), "address_mode") {
		t.Fatalf("empty = %d %s %v", code, errw, s.reqs)
	}
}

func TestNodeShowAndSavedLineForOff(t *testing.T) {
	for want, n := range map[string]map[string]any{
		"off, 203.0.113.9":                 {"address_mode": "off", "effective_ip": "203.0.113.9", "address_watched": false},
		"off, no public address":           {"address_mode": "off", "effective_ip": "", "address_watched": false},
		"fixed, 203.0.113.10, not watched": {"address_mode": "fixed", "public_ip": "203.0.113.10", "address_watched": false},
		"fixed, 203.0.113.10":              {"address_mode": "fixed", "public_ip": "203.0.113.10", "address_watched": true},
	} {
		if got := publicAddressRow(n); got != want {
			t.Errorf("publicAddressRow = %q, want %q", got, want)
		}
	}
	want := "h4: Saved. Off, stackr does not follow this node's address, site records use its own public address if it has one"
	if got := savedLine("h4", "", map[string]any{"address_mode": "off"}); got != want {
		t.Errorf("savedLine = %q", got)
	}
}

func TestNodeShowNoIPv4Yet(t *testing.T) {
	n := map[string]any{"address_mode": "automatic", "effective_ip": "2001:db8::1", "address_no_ipv4": true}
	if got, want := publicAddressRow(n), "automatic, 2001:db8::1 (no IPv4 address found yet)"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	n["address_no_ipv4"] = false
	if got := publicAddressRow(n); strings.Contains(got, "no IPv4") {
		t.Errorf("%q", got)
	}
}

func TestNodeShowRowsFromRecordsAt(t *testing.T) {
	for _, c := range []struct {
		name string
		n    map[string]any
		want string
	}{
		{"off held", map[string]any{"address_mode": "off", "records_at": []any{"203.0.113.7"}, "effective_ip": "203.0.113.8"}, "off, 203.0.113.7"},
		{"off differ", map[string]any{"address_mode": "off", "records_at": []any{"203.0.113.7", "203.0.113.8"}}, "off, records differ: 203.0.113.7, 203.0.113.8"},
		{"off none yet", map[string]any{"address_mode": "off", "records_at": []any{}, "effective_ip": "203.0.113.8"}, "off, no records yet (new ones get 203.0.113.8)"},
		{"off nothing", map[string]any{"address_mode": "off", "records_at": []any{}, "effective_ip": ""}, "off, no public address"},
		{"off older server", map[string]any{"address_mode": "off", "effective_ip": "203.0.113.8"}, "off, 203.0.113.8"},
		{"off older server nothing", map[string]any{"address_mode": "off"}, "off, no public address"},
		{"automatic held", map[string]any{"address_mode": "automatic", "records_at": []any{"203.0.113.7"}, "effective_ip": "203.0.113.7"}, "automatic, 203.0.113.7"},
		{"automatic differ", map[string]any{"address_mode": "automatic", "records_at": []any{"a", "b"}}, "automatic, records differ: a, b"},
		{"automatic none yet", map[string]any{"address_mode": "automatic", "records_at": []any{}, "effective_ip": "203.0.113.7"}, "automatic, no records yet (new ones get 203.0.113.7)"},
		{"automatic none yet v6", map[string]any{"address_mode": "automatic", "records_at": []any{}, "effective_ip": "2001:db8::1", "address_no_ipv4": true}, "automatic, no records yet (new ones get 2001:db8::1) (no IPv4 address found yet)"},
		{"automatic held v6 only", map[string]any{"address_mode": "automatic", "records_at": []any{"203.0.113.7"}, "effective_ip": "2001:db8::1", "address_no_ipv4": true}, "automatic, 203.0.113.7 (no new IPv4 address in use)"},
		{"automatic nothing", map[string]any{"address_mode": "automatic", "records_at": []any{}}, "automatic"},
		{"automatic waiting", map[string]any{"address_mode": "automatic", "records_at": []any{"185.88.50.10"}, "effective_ip": "185.88.50.10", "address_waiting": "185.88.60.90", "found_ip": "185.88.50.10", "found_at": "2026-12-15T10:00:00Z"},
			"automatic, 185.88.50.10 (new address 185.88.60.90 is waiting, see: stkr server address) (found 185.88.50.10 on 15-12)"},
		{"automatic waiting found is the waiting one", map[string]any{"address_mode": "automatic", "records_at": []any{"185.88.50.10"}, "address_waiting": "185.88.60.90", "found_ip": "185.88.60.90"},
			"automatic, 185.88.50.10 (new address 185.88.60.90 is waiting, see: stkr server address)"},
	} {
		if got := publicAddressRow(c.n); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRecordsRowWaiting(t *testing.T) {
	if got := recordsRow(map[string]any{"address_records": "waiting"}); got != "waiting for an address" {
		t.Errorf("recordsRow = %q", got)
	}
	if got := recordsRow(map[string]any{"address_records": "waiting", "address_mode": "automatic", "records_at": []any{"203.0.113.7"}}); got != "left as they are, no new address in use" {
		t.Errorf("records held, no new address: %q", got)
	}
	if got := recordsRow(map[string]any{"address_records": "waiting", "address_mode": "automatic", "address_waiting": "203.0.113.20"}); !strings.Contains(got, "until you confirm the new address") {
		t.Errorf("a waiting change: %q", got)
	}
	if got := recordsRow(map[string]any{"address_records": "waiting", "address_mode": "off", "address_waiting": ""}); !strings.Contains(got, "no public address to write") {
		t.Errorf("an Off node: %q", got)
	}
	want := "h4: Saved. Automatic, stackr is looking for the address, see: stkr node show h4"
	if got := savedLine("h4", "automatic", map[string]any{"address_mode": "automatic", "address_records": "waiting"}); got != want {
		t.Errorf("savedLine = %q", got)
	}
}

func TestNodeSetAutomaticNamesTheOtherAddresses(t *testing.T) {
	s := &addrServer{plan: `{"node":"home","typed":"203.0.113.10","found":"203.0.113.20","others":["203.0.113.30"],"zones":[],"left":[],"files":[],"unread":[]}`}
	s.serve(t)
	code, _, errw := cli(t, "node", "set", "home", "--public-ip", "")
	if code != 3 || !strings.Contains(errw, "Switch home to Automatic?") || s.saw("PUT") {
		t.Fatalf("= %d %s %v", code, errw, s.reqs)
	}
	if code, out, errw := cli(t, "-y", "node", "set", "home", "--public-ip", ""); code != 0 || !strings.Contains(out, "Records at 203.0.113.30 move too.") {
		t.Fatalf("with -y = %d %s %s", code, out, errw)
	}
}
