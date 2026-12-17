package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A change that flips an address answers 409 with a list and a code: --yes
// prints the list and sends the code back; without it the call stops after
// the list.
func TestTierSetConfirmsWithTheCode(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	codes := []string{"c0de0001"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		defer mu.Unlock()
		reqs = append(reqs, req.Method+" "+req.URL.Path+" "+string(b))
		if strings.Contains(string(b), `"confirm":"`+codes[0]+`"`) {
			_, _ = io.WriteString(w, `{"slug":"prod"}`)
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"x","status":409,"code":"`+codes[0]+`","flips":[{"host":"b.acme.dev","to_private":true},{"host":"a.acme.dev","to_private":false}]}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, errw := cli(t, "tier", "set", "prod", "--tile-ingress", "direct", "--yes")
	if code != 0 || len(reqs) != 2 || !strings.Contains(reqs[1], `"confirm":"c0de0001"`) {
		t.Fatalf("set --yes = %d %q %s", code, reqs, errw)
	}
	if a, b := strings.Index(out+errw, "a.acme.dev becomes public"), strings.Index(out+errw, "b.acme.dev becomes private"); a < 0 || b < 0 || a > b {
		t.Errorf("list = %q, want the address that becomes public first", out+errw)
	}
	reqs = nil
	if code, _, _ := cli(t, "tier", "set", "prod", "--tile-ingress", "direct"); code == 0 || len(reqs) != 1 {
		t.Errorf("set without --yes = %d %q, want a stop after the list", code, reqs)
	}
}

// Only an answer with a list is a question. Any other refusal is printed as
// it is: asked nothing, sent once, and after a yes it never says that nothing
// was done (a change can be saved while the DNS provider refuses its records).
func TestAnErrorWithACodeIsNotTheList(t *testing.T) {
	var answers []string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, answers[min(calls, len(answers)-1)])
		calls++
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	const refused = `{"error":"Cloudflare refused: Internal error","status":409,"code":"conflict"}`
	answers = []string{refused}
	code, out, errw := cli(t, "tier", "set", "prod", "--tile-ingress", "direct", "--yes")
	if all := out + errw; code == 0 || calls != 1 || strings.Contains(all, "This change") || !strings.Contains(all, "Cloudflare refused") {
		t.Errorf("plain refusal = %d, %d calls, %q", code, calls, all)
	}
	calls = 0
	answers = []string{`{"error":"x","status":409,"code":"c0de0001","flips":[{"host":"a.acme.dev","to_private":false}]}`, refused}
	code, out, errw = cli(t, "tier", "set", "prod", "--tile-ingress", "direct", "--yes")
	if all := out + errw; code == 0 || calls != 2 || strings.Contains(all, "Nothing was done") || !strings.Contains(all, "Cloudflare refused") {
		t.Errorf("refusal after the yes = %d, %d calls, %q", code, calls, all)
	}
}

// Removing the Tailscale connector never falls back to a plain delete when
// reading its state failed.
func TestUninstallStopsOnFailedRead(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		reqs = append(reqs, req.Method+" "+req.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	if code, _, _ := cli(t, "server", "connectors", "uninstall", "ts1", "-y"); code == 0 {
		t.Errorf("uninstall went on after a failed read: %q", reqs)
	}
	for _, r := range reqs {
		if strings.HasPrefix(r, "DELETE") {
			t.Errorf("a plain delete ran: %q", reqs)
		}
	}
}

// The tier verbs, env lock and the --tier / --pr param scopes reach their routes.
func TestTierRoutes(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	const org = "/api/v1/orgs/acme"
	for args, want := range map[string]string{
		"tier add qa":         "POST " + org + `/tiers {"slug":"qa"}`,
		"tier rename qa test": "PATCH " + org + `/tiers/qa {"slug":"test"}`,
		"tier order dev prod": "PUT " + org + `/tiers/order {"slugs":["dev","prod"]}`,
		"tier lock prod":      "PATCH " + org + `/tiers/prod {"locked":true}`,
		"tier unlock prod":    "PATCH " + org + `/tiers/prod {"locked":false}`,
		"tier set prod --tile-ingress proxy --pin eu-prod --yes": "PATCH " + org + `/tiers/prod {"pin":"eu-prod","tile_ingress":"proxy"}`,
		"tier set prod --pin=":                "PATCH " + org + `/tiers/prod {"pin":""}`,
		"tier set pr --tile-ingress direct":   "PUT " + org + `/tiers/pr {"tile_ingress":"direct"}`,
		"tier set pr --tile-ingress proxy -y": "PUT " + org + `/tiers/pr {"tile_ingress":"proxy"}`,
		"tier rm qa -y":                       "DELETE " + org + "/tiers/qa {}",
		"env lock --stack shop --env demo":    "PATCH " + org + `/stacks/shop/envs/demo {"locked":true}`,
		"env unlock --stack shop --env x":     "PATCH " + org + `/stacks/shop/envs/x {"locked":false}`,
		"params get --tier prod":              "GET " + org + "/tiers/prod/params ",
		"params get --pr --stack shop":        "GET " + org + "/stacks/shop/pr/params ",
		"params get --pr --level org":         "GET " + org + "/pr/params ",
		"params get --tier prod --reveal":     "GET " + org + "/tiers/prod/params/secrets ",
	} {
		r.reqs = nil
		if code, _, errw := cli(t, strings.Fields(args)...); code != 0 {
			t.Errorf("%s = %d %s", args, code, errw)
		}
		if len(r.reqs) != 1 || r.reqs[0] != want {
			t.Errorf("%s sent %q, want %q", args, r.reqs, want)
		}
	}
	r.reqs = nil
	if code, _, _ := cli(t, "tier", "rm", "qa"); code == 0 || len(r.reqs) != 0 {
		t.Errorf("tier rm without -y = %d, sent %q", code, r.reqs)
	}
	for _, args := range []string{
		"tier set prod", "tier set pr --pin eu-prod",
		"params get --pr", "params get --tier prod --pr", "params get --tier prod --env dev",
		"params get --pr --level env", "params get --tier prod --level env",
	} {
		r.reqs = nil
		if code, _, _ := cli(t, strings.Fields(args)...); code == 0 || len(r.reqs) != 0 {
			t.Errorf("%s = %d, sent %q; want a refusal", args, code, r.reqs)
		}
	}
	if code, _, _ := cli(t, "volume", "ls", "--tier", "prod"); code == 0 {
		t.Error("volume ls took --tier")
	}
	r.reqs = nil
	cli(t, "params", "set", "db.host=h", "--tier", "prod")
	if want := "PATCH " + org + `/tiers/prod/params [{"collection":"db","kind":"param","name":"host","value":"h"}]`; len(r.reqs) != 1 || r.reqs[0] != want {
		t.Errorf("params set --tier sent %q, want %q", r.reqs, want)
	}
}
