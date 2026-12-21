package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTS is Tailscale's API: OAuth token, keys, split DNS.
type fakeTS struct {
	*httptest.Server
	mu        sync.Mutex
	secret    string
	keyBody   map[string]any
	keyCode   int
	dnsCode   int
	patchCode int
	patchBody string
	tokCode   int
	keyMsg    string
	scope     string
	keyPosts  int
	split     map[string][]string
	delCode   int
	delPaths  []string
}

func newFakeTS(t *testing.T) *fakeTS {
	f := &fakeTS{secret: "s3cret", scope: "auth_keys dns", keyCode: 200, dnsCode: 200, split: map[string][]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if f.tokCode != 0 {
			w.WriteHeader(f.tokCode)
			return
		}
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_secret") != f.secret {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		f.mu.Lock()
		sc := f.scope
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600,"scope":"` + sc + `"}`))
	})
	mux.HandleFunc("/api/v2/tailnet/-/keys", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.keyPosts++
		_ = json.NewDecoder(r.Body).Decode(&f.keyBody)
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		if f.keyCode != 200 {
			w.WriteHeader(f.keyCode)
			msg := firstNonEmpty(f.keyMsg, "requested tags [tag:stackr] are invalid or not permitted")
			_, _ = w.Write([]byte(`{"message":"` + msg + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"key":"tskey-auth-abc"}`))
	})
	mux.HandleFunc("/api/v2/tailnet/-/dns/split-dns", func(w http.ResponseWriter, r *http.Request) {
		if f.dnsCode != 200 {
			w.WriteHeader(f.dnsCode)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == "PATCH" {
			bb, _ := io.ReadAll(r.Body)
			f.patchBody = string(bb)
			r.Body = io.NopCloser(bytes.NewReader(bb))
		}
		if r.Method == "PATCH" && f.patchCode != 0 {
			w.WriteHeader(f.patchCode)
			return
		}
		if r.Method == "PATCH" {
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			for k, v := range m {
				if v == nil {
					delete(f.split, k)
					continue
				}
				var ips []string
				for _, x := range v.([]any) {
					ips = append(ips, x.(string))
				}
				f.split[k] = ips
			}
		}
		_ = json.NewEncoder(w).Encode(f.split)
	})
	mux.HandleFunc("/api/v2/device/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.delPaths = append(f.delPaths, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		if f.delCode != 0 {
			w.WriteHeader(f.delCode)
			_, _ = w.Write([]byte(`{"message":"not allowed"}`))
		}
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

type joinCall struct {
	s   Settings
	key string
}

func newTestServer(t *testing.T, ts *fakeTS) (*Server, *[]joinCall, *error) {
	api := NewTSAPI()
	api.Base = ts.URL
	rt := NewRuntime(noStackr{}, api, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var calls []joinCall
	var joinErr error
	rt.Joiner = func(_ context.Context, s Settings, k string) (*Node, error) {
		calls = append(calls, joinCall{s, k})
		return nil, joinErr
	}
	// Enrol keeps the node; a nil node is fine for these tests.
	return &Server{RT: rt, API: api}, &calls, &joinErr
}

func post(t *testing.T, s *Server, path string, body any) (int, map[string]any) {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", path, bytes.NewReader(b))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func fieldOf(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	f, _ := e["fields"].([]any)
	if len(f) == 0 {
		return ""
	}
	return f[0].(map[string]any)["field"].(string)
}

func TestSetupTailscale(t *testing.T) {
	ts := newFakeTS(t)
	s, calls, joinErr := newTestServer(t, ts)
	vals := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret"}

	code, out := post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	st := out["settings"].(map[string]any)
	if st["tag"] != "tag:stackr" || st["device_name"] != "stackr" || st["oauth_secret"] != "s3cret" || out["name"] != "Tailscale" {
		t.Fatalf("settings: %v", out)
	}
	if len(*calls) != 1 || (*calls)[0].key != "tskey-auth-abc" {
		t.Fatalf("join calls: %v", *calls)
	}
	create := ts.keyBody["capabilities"].(map[string]any)["devices"].(map[string]any)["create"].(map[string]any)
	if create["reusable"] != false || create["ephemeral"] != false || create["preauthorized"] != true || create["tags"].([]any)[0] != "tag:stackr" {
		t.Fatalf("key body: %v", ts.keyBody)
	}
	if strings.Contains(string(mustJSON(out)), "tskey-auth") {
		t.Fatal("auth key leaked into settings")
	}

	// edit without identity change and without reenrol: no new join
	code, _ = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"oauth_secret": ""}, "settings": st})
	if code != 200 || len(*calls) != 1 {
		t.Fatalf("edit: %d calls=%d", code, len(*calls))
	}
	// identity change without reenrol is refused and joins nothing
	code, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"device_name": "other"}, "settings": st})
	if code != 400 || fieldOf(out) != "device_name" || len(*calls) != 1 {
		t.Fatalf("identity change: %d %v calls=%d", code, out, len(*calls))
	}
	code, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"tag": "tag:other"}, "settings": st})
	if code != 400 || fieldOf(out) != "tag" || len(*calls) != 1 {
		t.Fatalf("tag change: %d %v calls=%d", code, out, len(*calls))
	}
	// reenrol joins again
	code, _ = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"reenrol": "true"}, "settings": st})
	if code != 200 || len(*calls) != 2 {
		t.Fatalf("reenrol: %d calls=%d", code, len(*calls))
	}

	// bad secret
	code, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"oauth_client_id": "id", "oauth_secret": "nope"}})
	if code != 400 || fieldOf(out) != "oauth_secret" {
		t.Fatalf("bad secret: %d %v", code, out)
	}
	// DNS not readable
	ts.dnsCode = 403
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 400 || fieldOf(out) != "oauth_secret" {
		t.Fatalf("dns: %d %v", code, out)
	}
	ts.dnsCode = 200
	// tag not owned: key refused, snippet under 500 chars
	ts.keyCode = 400
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	// the default tag was used: the error is form level, not under the empty field
	em := out["error"].(map[string]any)
	msg, _ := em["message"].(string)
	if code != 403 || fieldOf(out) != "" || !strings.Contains(msg, "tag:stackr is not in tagOwners, or your OAuth client was made without tag:stackr") || len(msg) > 500 {
		t.Fatalf("default tag: %d %d %v", code, len(msg), out)
	}
	// a typed tag keeps the error under its field, same wording
	typed := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret", "tag": "tag:mine"}
	code, out = post(t, s, "/v1/setup", map[string]any{"values": typed})
	msg = out["error"].(map[string]any)["fields"].([]any)[0].(map[string]any)["message"].(string)
	if code != 400 || fieldOf(out) != "tag" || !strings.Contains(msg, "tag:mine is not in tagOwners, or your OAuth client was made without tag:mine") {
		t.Fatalf("typed tag: %d %v", code, out)
	}
	// a refusal that does not mention the tag never gets the tag message
	ts.keyCode, ts.keyMsg = 400, "bad request"
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if m := msgOf(out); code != 403 || m != "Tailscale refused this: bad request" || strings.Contains(m, "tagOwners") {
		t.Fatalf("no tag in text: %d %v", code, out)
	}
	ts.keyCode, ts.keyMsg = 200, ""
	// join refused
	*joinErr = errors.New("backend: requested tags are invalid or not permitted")
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 400 || fieldOf(out) != "tag" {
		t.Fatalf("join refused: %d %v", code, out)
	}
	// missing fields
	code, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "tailscale"}})
	if code != 400 {
		t.Fatalf("missing: %d %v", code, out)
	}
}

func TestSetupHeadscale(t *testing.T) {
	ts := newFakeTS(t)
	s, calls, _ := newTestServer(t, ts)
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"pass"}`))
			return
		}
		w.WriteHeader(404)
	}))
	defer hs.Close()
	s.HC = hs.Client()
	vals := map[string]string{"mode": "headscale", "control_url": hs.URL, "preauth_key": "hskey"}
	code, out := post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 200 || len(*calls) != 1 || (*calls)[0].key != "hskey" || (*calls)[0].s.ControlURL != hs.URL {
		t.Fatalf("%d %v %v", code, out, *calls)
	}
	if out["name"] != "Headscale" || strings.Contains(string(mustJSON(out)), "hskey") {
		t.Fatalf("answer: %v", out)
	}
	// unreachable
	vals["control_url"] = "https://127.0.0.1:1"
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 400 || fieldOf(out) != "control_url" {
		t.Fatalf("unreachable: %d %v", code, out)
	}
	if !strings.Contains(string(mustJSON(out)), "Headscale must be reachable from the internet. A private address will not work.") {
		t.Fatalf("unreachable message: %v", out)
	}
	// a public-looking name that does not answer is down or wrong, not private
	vals["control_url"] = "https://headscale-test.invalid"
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 400 || !strings.Contains(string(mustJSON(out)), "Can't reach Headscale at headscale-test.invalid. Check it is running.") {
		t.Fatalf("down: %d %v", code, out)
	}
	// plain http refused, no key refused
	code, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "headscale", "control_url": "http://x.com"}})
	if code != 400 || fieldOf(out) != "control_url" {
		t.Fatalf("http: %d %v", code, out)
	}
	vals["control_url"] = hs.URL
	delete(vals, "preauth_key")
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 400 || fieldOf(out) != "preauth_key" {
		t.Fatalf("nokey: %d %v", code, out)
	}
}

func TestValidateShowTrusted(t *testing.T) {
	ts := newFakeTS(t)
	s, _, _ := newTestServer(t, ts)
	good := map[string]any{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret", "tag": "tag:stackr", "device_name": "stackr"}
	if code, _ := post(t, s, "/v1/validate", map[string]any{"settings": good}); code != 200 {
		t.Fatal("validate good")
	}
	bad := map[string]any{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "x", "tag": "tag:stackr", "device_name": "stackr"}
	if code, out := post(t, s, "/v1/validate", map[string]any{"settings": bad}); code != 403 {
		t.Fatalf("validate bad: %d %v", code, out)
	}
	hsSet := map[string]any{"mode": "headscale", "control_url": "https://hs.example.com", "tag": "tag:stackr", "device_name": "stackr"}
	if code, out := post(t, s, "/v1/validate", map[string]any{"settings": hsSet}); code != 200 || len(out) != 0 {
		t.Fatalf("headscale validate: %d %v", code, out)
	}
	code, out := post(t, s, "/v1/show", map[string]any{"settings": good})
	if code != 200 || strings.Contains(string(mustJSON(out)), "s3cret") {
		t.Fatalf("show: %v", out)
	}
	code, out = post(t, s, "/v1/tile-ingress/trusted", map[string]any{"settings": good, "ingress": "tailscale"})
	if r, ok := out["ranges"].([]any); code != 200 || !ok || len(r) != 0 {
		t.Fatalf("trusted: %v", out)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestAdvertiseTagsOnlyForOAuthKeys(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hs := newNode(Settings{Mode: modeHeadscale, Tag: "tag:stackr"}, nil, "k", t.TempDir(), log)
	if len(hs.srv.AdvertiseTags) != 0 {
		t.Fatalf("headscale advertises %v", hs.srv.AdvertiseTags)
	}
	ts := newNode(Settings{Mode: modeTailscale, Tag: "tag:stackr"}, nil, "k", t.TempDir(), log)
	if len(ts.srv.AdvertiseTags) != 1 || ts.srv.AdvertiseTags[0] != "tag:stackr" {
		t.Fatalf("tailscale advertises %v", ts.srv.AdvertiseTags)
	}
}

func msgOf(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	if f, _ := e["fields"].([]any); len(f) > 0 {
		return f[0].(map[string]any)["message"].(string)
	}
	m, _ := e["message"].(string)
	return m
}

func errFields(out map[string]any) map[string]string {
	m := map[string]string{}
	e, _ := out["error"].(map[string]any)
	f, _ := e["fields"].([]any)
	for _, x := range f {
		o := x.(map[string]any)
		m[o["field"].(string)] = o["message"].(string)
	}
	return m
}

// item 3
func TestJoinErrClassification(t *testing.T) {
	hs := Settings{Mode: modeHeadscale, Tag: "tag:stackr"}
	tsm := Settings{Mode: modeTailscale, Tag: "tag:stackr"}
	for _, c := range []struct {
		s     Settings
		err   string
		field string
		msg   string
	}{
		{hs, "backend: invalid key", "preauth_key", "Headscale refused this key: it is invalid, expired or already used."},
		{hs, "unauthorized", "preauth_key", "Headscale refused this key: it is invalid, expired or already used."},
		{hs, "auth key expired", "preauth_key", "Headscale refused this key: it is invalid, expired or already used."},
		{hs, "auth key already used", "preauth_key", "Headscale refused this key: it is invalid, expired or already used."},
		{hs, "requested tags [tag:stackr] are invalid or not permitted", "tag", "Headscale did not accept this tag. Check tagOwners."},
		{tsm, "requested tags are invalid or not permitted", "tag", "tag:stackr is not in tagOwners, or your OAuth client was made without tag:stackr. Add the tag, then make a new OAuth client with it."},
		{hs, "context deadline exceeded", "control_url", timeoutMsg},
		{tsm, "tskey-auth-SECRET1 something odd", "", ""},
	} {
		err := joinErr(c.s, errors.New(c.err))
		var we *wireErr
		if !errors.As(err, &we) {
			t.Fatal(err)
		}
		if c.field == "" {
			if len(we.fields) != 0 || strings.Contains(we.msg, "SECRET1") {
				t.Fatalf("%q: %v", c.err, we)
			}
			continue
		}
		if len(we.fields) != 1 || we.fields[0].Field != c.field || we.fields[0].Message != c.msg {
			t.Fatalf("%q: %+v", c.err, we.fields)
		}
	}
	// key error on the tailscale side is not a form field
	var we *wireErr
	errors.As(joinErr(tsm, errors.New("invalid key")), &we)
	if len(we.fields) != 0 || we.kind != "retry" {
		t.Fatalf("%+v", we)
	}
}

// item 2
func TestTailscaleModeDropsControlURL(t *testing.T) {
	ts := newFakeTS(t)
	s, calls, _ := newTestServer(t, ts)
	old := map[string]any{"mode": "headscale", "control_url": "https://hs.example.com", "tag": "tag:stackr", "device_name": "stackr"}
	vals := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret", "reenrol": "true"}
	code, out := post(t, s, "/v1/setup", map[string]any{"values": vals, "settings": old})
	if code != 200 || len(*calls) != 1 || (*calls)[0].s.ControlURL != "" {
		t.Fatalf("%d %v %+v", code, out, *calls)
	}
	if _, has := out["settings"].(map[string]any)["control_url"]; has {
		t.Fatalf("control_url kept: %v", out)
	}
}

type countStackr struct {
	noStackr
	n int
}

func (c *countStackr) SetWarning(context.Context, string, string) error { c.n++; return nil }
func (c *countStackr) ClearWarning(context.Context, string) error       { c.n++; return nil }

// items 6 and 7
func TestOAuthCheckAndNoWarningsFromSetup(t *testing.T) {
	ts := newFakeTS(t)
	s, calls, _ := newTestServer(t, ts)
	cs := &countStackr{}
	s.RT.Warn = newWarner(cs)
	vals := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret"}
	try := func() (int, map[string]any) {
		return post(t, s, "/v1/setup", map[string]any{"values": vals})
	}
	// real refusal
	ts.tokCode = 401
	code, out := try()
	if code != 400 || fieldOf(out) != "oauth_secret" || !strings.Contains(msgOf(out), "refused") {
		t.Fatalf("refused: %d %v", code, out)
	}
	// 5xx is not blamed on the secret
	ts.tokCode = 503
	code, out = try()
	if code != 503 || fieldOf(out) != "" || msgOf(out) != "Could not reach Tailscale. Try again." {
		t.Fatalf("5xx: %d %v", code, out)
	}
	ts.tokCode = 0
	// transport error
	api := s.API
	base := api.Base
	api.Base = "http://127.0.0.1:1"
	code, out = try()
	if code != 503 || fieldOf(out) != "" || msgOf(out) != "Could not reach Tailscale. Try again." {
		t.Fatalf("transport: %d %v", code, out)
	}
	api.Base = base
	// dns write missing: read works, PATCH refused
	ts.patchCode = 403
	code, out = try()
	if code != 400 || fieldOf(out) != "oauth_secret" || msgOf(out) != "This OAuth client is missing DNS Write. Make a new one with General > DNS > Write." {
		t.Fatalf("dns: %d %v", code, out)
	}
	ts.patchCode = 0
	// auth_keys missing
	ts.keyCode, ts.keyMsg = 403, "calling actor does not have enough permissions"
	code, out = try()
	if code != 400 || fieldOf(out) != "oauth_secret" || !strings.HasPrefix(msgOf(out), "This OAuth client is missing Auth Keys Write. Make a new one with Keys > Auth Keys > Write and tag:stackr.") {
		t.Fatalf("auth_keys: %d %v", code, out)
	}
	ts.keyCode = 200
	if cs.n != 0 || len(*calls) != 0 {
		t.Fatalf("setup touched warnings (%d) or joined (%d)", cs.n, len(*calls))
	}
	// validate: 5xx is retry, not a refusal
	ts.tokCode = 500
	s.API.tok = map[string]cachedTok{}
	good := map[string]any{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret", "tag": "tag:stackr", "device_name": "stackr"}
	if code, _ := post(t, s, "/v1/validate", map[string]any{"settings": good}); code != 503 {
		t.Fatalf("validate 5xx: %d", code)
	}
}

// item 8
func TestHeadscaleKeyWithoutReenrolRefused(t *testing.T) {
	ts := newFakeTS(t)
	s, calls, _ := newTestServer(t, ts)
	old := map[string]any{"mode": "headscale", "control_url": "https://hs.example.com", "tag": "tag:stackr", "device_name": "stackr"}
	code, out := post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"preauth_key": "newkey"}, "settings": old})
	if code != 400 || fieldOf(out) != "preauth_key" || msgOf(out) != "Turn on Join again to use this key." || len(*calls) != 0 {
		t.Fatalf("%d %v", code, out)
	}
}

// item 9
func TestHeadscaleAddressRules(t *testing.T) {
	ts := newFakeTS(t)
	s, calls, _ := newTestServer(t, ts)
	for _, u := range []string{
		"http://hs.example.com", "hs.example.com", "https://", "https://hs.example.com/sub",
		"https://hs.example.com?x=1", "https://hs.example.com#f", "https://user:pw@hs.example.com", "https://hs.example.com/?",
	} {
		code, out := post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "headscale", "control_url": u, "preauth_key": "k"}})
		if code != 400 || fieldOf(out) != "control_url" || !strings.HasPrefix(msgOf(out), "Starts with https://") || strings.Contains(string(mustJSON(out)), "pw") || strings.Contains(msgOf(out), "\n") {
			t.Fatalf("%q: %d %v", u, code, out)
		}
	}
	if len(*calls) != 0 {
		t.Fatal("joined")
	}
	for in, want := range map[string]string{"https://h.io": "https://h.io", "https://h.io/": "https://h.io", "https://h.io:8443/": "https://h.io:8443"} {
		got, ok := cleanControlURL(in)
		if !ok || got != want {
			t.Fatalf("%q: %q %v", in, got, ok)
		}
	}
	// probe goes to <base>/health once, whether or not the address ends in a slash
	var paths []string
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { paths = append(paths, r.URL.Path) }))
	defer hs.Close()
	s.HC = hs.Client()
	post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "headscale", "control_url": hs.URL + "/", "preauth_key": "k"}})
	if len(paths) != 1 || paths[0] != "/health" {
		t.Fatalf("probe paths %v", paths)
	}
}

// item 10
func TestHeadscaleJoinChecks(t *testing.T) {
	ts := newFakeTS(t)
	s, _, _ := newTestServer(t, ts)
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer hs.Close()
	s.HC = hs.Client()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var backend string
	var tags []string
	var last *Node
	s.RT.Joiner = func(_ context.Context, st Settings, k string) (*Node, error) {
		n := newNode(st, NewSealedStore(noStackr{}, time.Second), k, t.TempDir(), log)
		n.poll = func(context.Context) (string, []netip.Addr) { return backend, nil }
		n.tagsFn = func(context.Context) []string { return tags }
		last = n
		return n, nil
	}
	vals := map[string]string{"mode": "headscale", "control_url": hs.URL, "preauth_key": "k"}
	backend, tags = "Running", nil
	code, out := post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 400 || fieldOf(out) != "preauth_key" || msgOf(out) != "Delete the stackr node in Headscale, make a new key with --tags tag:stackr, then Connect." || !last.closed || s.RT.pending != nil {
		t.Fatalf("no tag: %d %v", code, out)
	}
	// waiting for approval: the node stays pending, not closed (the key is one-use)
	backend, tags = "NeedsMachineAuth", nil
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 200 || last.closed || s.RT.pending != last {
		t.Fatalf("waiting: %d %v closed=%v", code, out, last.closed)
	}
	backend, tags = "Running", []string{"tag:stackr"}
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 200 || last.closed {
		t.Fatalf("ok: %d %v", code, out)
	}
}

// DNS write proof: an empty PATCH; only 401/403 blocks.
func TestDNSWriteProof(t *testing.T) {
	ts := newFakeTS(t)
	s, _, _ := newTestServer(t, ts)
	vals := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret"}
	ts.split["x.test"] = []string{"1.1.1.1"}
	code, out := post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 200 || ts.patchBody != "{}" || len(ts.split["x.test"]) != 1 {
		t.Fatalf("2xx: %d %v body=%q", code, out, ts.patchBody)
	}
	ts.patchCode = 403
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 400 || fieldOf(out) != "oauth_secret" || msgOf(out) != "This OAuth client is missing DNS Write. Make a new one with General > DNS > Write." {
		t.Fatalf("403: %d %v", code, out)
	}
	ts.patchCode = 400
	code, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	if code != 200 {
		t.Fatalf("400 must not block: %d %v", code, out)
	}
}

// item 11 and all errors in one round
func TestFormatErrorsInOneRound(t *testing.T) {
	ts := newFakeTS(t)
	s, calls, _ := newTestServer(t, ts)
	code, out := post(t, s, "/v1/setup", map[string]any{"values": map[string]string{
		"mode": "tailscale", "oauth_client_id": "tskey-client-abc", "tag": "stackr", "device_name": "-Bad_Name",
	}})
	f := errFields(out)
	if code != 400 || f["oauth_client_id"] != "This is the secret. Paste the client ID." || f["tag"] != "Did you mean tag:stackr?" ||
		!strings.Contains(f["device_name"], "lowercase letters, digits and hyphens") || f["oauth_secret"] == "" {
		t.Fatalf("%d %v", code, f)
	}
	// whitespace-only is empty
	_, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "tailscale", "oauth_client_id": "  ", "oauth_secret": " \t"}})
	f = errFields(out)
	if f["oauth_client_id"] == "" || f["oauth_secret"] == "" {
		t.Fatalf("blank: %v", f)
	}
	// upper-case tag is lowered; 64-char device name refused
	code, _ = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret", "tag": "TAG:Stackr"}})
	if code != 200 || (*calls)[0].s.Tag != "tag:stackr" {
		t.Fatalf("lower: %d %+v", code, *calls)
	}
	_, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret", "device_name": strings.Repeat("a", 64)}})
	if errFields(out)["device_name"] == "" {
		t.Fatal("63 limit")
	}
	// several errors on a headscale edit too: address, key and tag together
	_, out = post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "headscale", "control_url": "http://x", "tag": "bad tag"}})
	f = errFields(out)
	if f["control_url"] == "" || f["tag"] == "" || f["preauth_key"] == "" {
		t.Fatalf("headscale: %v", f)
	}
}

// item 12
func TestSetupBudgetOnHangingControlServer(t *testing.T) {
	ts := newFakeTS(t)
	s, _, _ := newTestServer(t, ts)
	hang := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	s.HC = hang.Client()
	s.Budget = 150 * time.Millisecond
	start := time.Now()
	code, out := post(t, s, "/v1/setup", map[string]any{"values": map[string]string{"mode": "headscale", "control_url": hang.URL, "preauth_key": "k"}})
	if code != 400 || fieldOf(out) != "control_url" || msgOf(out) != timeoutMsg || time.Since(start) > 5*time.Second {
		t.Fatalf("%d %v %v", code, out, time.Since(start))
	}
	if setupBudget >= 30*time.Second {
		t.Fatal("budget must fit inside the adapter write timeout")
	}
}

func TestMintKeyRefusalShowsTailscaleReason(t *testing.T) {
	ts := newFakeTS(t)
	s, _, _ := newTestServer(t, ts)
	vals := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret", "tag": "tag:stackr"}
	ts.keyCode = 400
	_, out := post(t, s, "/v1/setup", map[string]any{"values": vals})
	if m := msgOf(out); !strings.Contains(m, "Tailscale said: requested tags [tag:stackr] are invalid or not permitted") {
		t.Fatalf("reason missing: %v", out)
	}
	ts.keyCode, ts.keyMsg = 403, "no access, key tskey-abc123 and "+strings.Repeat("A", 40)
	_, out = post(t, s, "/v1/setup", map[string]any{"values": vals})
	m := msgOf(out)
	if !strings.Contains(m, "missing Auth Keys Write") || !strings.Contains(m, "Tailscale said: no access") || strings.Contains(m, "tskey-abc123") || strings.Contains(m, "AAAAAAAA") {
		t.Fatalf("scope/redact: %q", m)
	}
}

func TestTokenScopeChecks(t *testing.T) {
	const keysMsg = "This OAuth client is missing Auth Keys Write. Make a new one with Keys > Auth Keys > Write and tag:stackr."
	const dnsMsg = "This OAuth client is missing DNS Write. Make a new one with General > DNS > Write."
	vals := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret"}
	cases := []struct {
		scope, want string
		keyCode     int
	}{
		{"dns", keysMsg, 200},
		{"dns auth_keys:read", keysMsg, 200},
		{"auth_keys", dnsMsg, 200},
		{"auth_keys dns:read", dnsMsg, 200},
		{"all", "", 200},
		{"auth_keys dns", "", 200},
		{"", "", 200},
		{"auth_keys dns", keysMsg, 404},
		{"", keysMsg, 404},
	}
	for _, c := range cases {
		ts := newFakeTS(t)
		s, _, _ := newTestServer(t, ts)
		ts.scope, ts.keyCode = c.scope, c.keyCode
		code, out := post(t, s, "/v1/setup", map[string]any{"values": vals})
		if c.want == "" {
			if code != 200 {
				t.Fatalf("%q: %d %v", c.scope, code, out)
			}
			continue
		}
		if code != 403 || fieldOf(out) != "" || msgOf(out) != c.want {
			t.Fatalf("%q/%d: %d %v", c.scope, c.keyCode, code, out)
		}
		if c.keyCode == 200 && ts.keyPosts != 0 {
			t.Fatalf("%q: key call made before the scope check", c.scope)
		}
	}
	ts := newFakeTS(t)
	s, _, _ := newTestServer(t, ts)
	ts.scope = "all:read"
	_, out := post(t, s, "/v1/setup", map[string]any{"values": vals})
	if m := msgOf(out); !strings.Contains(m, "Auth Keys Write and DNS Write") {
		t.Fatalf("both: %q", m)
	}
}

// devices:core in the token scope still passes the required-scope check.
func TestTokenScopeAllowsDevicesCore(t *testing.T) {
	for _, sc := range []string{"dns auth_keys devices:core", "dns auth_keys"} {
		ts := newFakeTS(t)
		s, _, _ := newTestServer(t, ts)
		ts.scope = sc
		vals := map[string]string{"mode": "tailscale", "oauth_client_id": "id", "oauth_secret": "s3cret"}
		if code, out := post(t, s, "/v1/setup", map[string]any{"values": vals}); code != 200 {
			t.Fatalf("%q: %d %v", sc, code, out)
		}
	}
}
