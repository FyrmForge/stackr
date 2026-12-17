package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func do(t *testing.T, method, u, token, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, u, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func getToken(t *testing.T, base string) string {
	t.Helper()
	resp, err := http.PostForm(base+"/api/v2/oauth/token", url.Values{"client_id": {"id"}, "client_secret": {"s"}, "grant_type": {"client_credentials"}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	if resp.StatusCode != 200 || tok.AccessToken == "" {
		t.Fatalf("token: %d %+v", resp.StatusCode, tok)
	}
	return tok.AccessToken
}

func TestToken(t *testing.T) {
	s, _ := newServer(t.TempDir(), "", "", "", "")
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	getToken(t, ts.URL)
	for _, v := range []url.Values{{}, {"client_id": {"id"}, "client_secret": {"bad"}}} {
		resp, _ := http.PostForm(ts.URL+"/api/v2/oauth/token", v)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%v: got %d", v, resp.StatusCode)
		}
	}
	if code, _ := do(t, "GET", ts.URL+"/api/v2/tailnet/-/dns/split-dns", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
}

func TestKeyMint(t *testing.T) {
	s, _ := newServer(t.TempDir(), "", "", "", "")
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	tok := getToken(t, ts.URL)
	path := ts.URL + "/api/v2/tailnet/-/keys"
	if code, _ := do(t, "POST", path, tok, `{"capabilities":{"devices":{"create":{"reusable":false}}}}`); code != http.StatusBadRequest {
		t.Fatalf("no tags: %d", code)
	}
	code, b := do(t, "POST", path, tok, `{"capabilities":{"devices":{"create":{"tags":["tag:stackr"]}}},"expirySeconds":600}`)
	var out struct{ Key string }
	_ = json.Unmarshal(b, &out)
	if code != 200 || !strings.HasPrefix(out.Key, "hskey-auth-stub-") {
		t.Fatalf("mint: %d %s", code, b)
	}
}

// A script stands in for headscale and checks the flags it is given.
func TestKeyMintCallsHeadscale(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "hs")
	script := "#!/bin/sh\necho \"$@\" > " + dir + "/args\necho '{\"id\":1,\"key\":\"hskey-auth-real\"}'\n"
	if err := os.WriteFile(sh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := newServer(dir, "", "", sh+" -c /x", "")
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	code, b := do(t, "POST", ts.URL+"/api/v2/tailnet/-/keys", getToken(t, ts.URL),
		`{"capabilities":{"devices":{"create":{"reusable":true,"tags":["tag:a","tag:b"]}}},"expirySeconds":60}`)
	if code != 200 || !strings.Contains(string(b), "hskey-auth-real") {
		t.Fatalf("mint: %d %s", code, b)
	}
	args, _ := os.ReadFile(dir + "/args")
	want := "-c /x preauthkeys create -o json --tags tag:a,tag:b -e 60s --reusable\n"
	if string(args) != want {
		t.Fatalf("args %q, want %q", args, want)
	}
}

// The request log has methods, paths and split DNS names, nothing secret.
func TestRequestLog(t *testing.T) {
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	s, _ := newServer(t.TempDir(), "", "", "", "")
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	tok := getToken(t, ts.URL)
	do(t, "PATCH", ts.URL+"/api/v2/tailnet/-/dns/split-dns", tok, `{"a.test":["10.0.0.1"],"b.test":null}`)
	out := buf.String()
	for _, want := range []string{"PATCH /api/v2/tailnet/-/dns/split-dns", "POST /api/v2/oauth/token", "set=[a.test] null=[b.test]"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, tok) || strings.Contains(out, "10.0.0.1") {
		t.Errorf("the log has a token or a value:\n%s", out)
	}
}

func TestSplitDNSRoundTrip(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.json")
	_ = os.WriteFile(base, []byte(`{"dns":{"magic_dns":true,"nameservers":{"global":["1.1.1.1"]}}}`), 0o644)
	cfg := filepath.Join(dir, "config.json")
	mark := filepath.Join(dir, "restarted")
	s, err := newServer(dir, base, cfg, "", "touch "+mark)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	tok := getToken(t, ts.URL)
	path := ts.URL + "/api/v2/tailnet/-/dns/split-dns"

	read := func() map[string][]string {
		code, b := do(t, "GET", path, tok, "")
		var m map[string][]string
		_ = json.Unmarshal(b, &m)
		if code != 200 {
			t.Fatalf("get: %d %s", code, b)
		}
		return m
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("starts empty, got %v", got)
	}
	do(t, "PUT", path, tok, `{"a.test":["10.0.0.1"],"b.test":["10.0.0.2"]}`)
	do(t, "PATCH", path, tok, `{"c.test":["10.0.0.3"],"a.test":null}`)
	want := map[string][]string{"b.test": {"10.0.0.2"}, "c.test": {"10.0.0.3"}}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Fatal("headscale was not restarted")
	}
	var c struct {
		DNS struct {
			Nameservers struct {
				Global []string
				Split  map[string][]string
			}
		}
	}
	b, _ := os.ReadFile(cfg)
	_ = json.Unmarshal(b, &c)
	if !reflect.DeepEqual(c.DNS.Nameservers.Split, want) || len(c.DNS.Nameservers.Global) != 1 {
		t.Fatalf("config: %s", b)
	}
	// state survives a restart of the fake
	s2, _ := newServer(dir, base, cfg, "", "")
	if !reflect.DeepEqual(s2.split, want) {
		t.Fatalf("reload: %v", s2.split)
	}
}

func TestDeleteDevice(t *testing.T) {
	s, _ := newServer(t.TempDir(), "", "", "", "")
	s.devices["n123"] = true
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	tok := getToken(t, ts.URL)
	u := ts.URL + "/api/v2/device/"
	if code, _ := do(t, "DELETE", u+"n123", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := do(t, "GET", u+"n123", tok, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("get: %d", code)
	}
	if code, b := do(t, "DELETE", u+"nope", tok, ""); code != http.StatusNotFound || !strings.Contains(string(b), `"message"`) {
		t.Fatalf("unknown: %d %s", code, b)
	}
	if code, _ := do(t, "DELETE", u+"n123", tok, ""); code != http.StatusOK || s.devices["n123"] {
		t.Fatalf("delete: %d %v", code, s.devices)
	}
	if code, _ := do(t, "DELETE", u+"n123", tok, ""); code != http.StatusNotFound {
		t.Fatalf("twice: %d", code)
	}
	// a client without the devices scope
	resp, _ := http.PostForm(ts.URL+"/api/v2/oauth/token", url.Values{"client_id": {"id"}, "client_secret": {"nodevices"}})
	var nt struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&nt)
	_ = resp.Body.Close()
	s.devices["n9"] = true
	if code, _ := do(t, "DELETE", u+"n9", nt.AccessToken, ""); code != http.StatusForbidden || !s.devices["n9"] {
		t.Fatalf("no scope: %d", code)
	}
}

func TestDeleteDeviceCallsHeadscale(t *testing.T) {
	dir := t.TempDir()
	sh := filepath.Join(dir, "hs")
	script := "#!/bin/sh\nif [ \"$1 $2\" = \"nodes list\" ]; then echo '[{\"id\":7}]'; else echo \"$@\" > " + dir + "/args; fi\n"
	if err := os.WriteFile(sh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := newServer(dir, "", "", sh, "")
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	tok := getToken(t, ts.URL)
	if code, _ := do(t, "DELETE", ts.URL+"/api/v2/device/8", tok, ""); code != http.StatusNotFound {
		t.Fatalf("unknown: %d", code)
	}
	if code, _ := do(t, "DELETE", ts.URL+"/api/v2/device/7", tok, ""); code != http.StatusOK {
		t.Fatalf("delete: %d", code)
	}
	if args, _ := os.ReadFile(dir + "/args"); string(args) != "nodes delete -i 7 --force\n" {
		t.Fatalf("args %q", args)
	}
}
