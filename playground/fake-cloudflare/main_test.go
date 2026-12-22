package main

import (
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type env struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// call makes the request the kind makes: a bearer token and the envelope back.
func call(t *testing.T, base, method, path, token, body string) (int, env) {
	t.Helper()
	req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e env
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return resp.StatusCode, e
}

func TestKindFlow(t *testing.T) {
	dir := t.TempDir()
	s, err := newServer(dir, "", []string{"cf.test", "b.test"})
	if err != nil {
		t.Fatal(err)
	}
	s.edgeIP = "127.0.0.1"
	api := httptest.NewServer(s.handler())
	defer api.Close()
	v4 := api.URL + "/client/v4"

	for _, tok := range []string{"", "bad"} {
		if code, e := call(t, v4, "GET", "/zones", tok, ""); code != 401 || e.Success || len(e.Errors) == 0 {
			t.Fatalf("token %q: %d %+v", tok, code, e)
		}
	}
	if code, e := call(t, v4, "GET", "/user/tokens/verify", "tok", ""); code != 200 || !strings.Contains(string(e.Result), `"active"`) {
		t.Fatalf("verify: %d %s", code, e.Result)
	}
	var ips struct {
		V4 []string `json:"ipv4_cidrs"`
	}
	if code, e := call(t, v4, "GET", "/ips", "", ""); code != 200 {
		t.Fatal(code)
	} else if json.Unmarshal(e.Result, &ips); len(ips.V4) != 1 || ips.V4[0] != "127.0.0.1/32" {
		t.Fatalf("ips: %s", e.Result)
	}

	// paging: two zones, one per page
	var zs []struct{ ID, Name, Status string }
	for page, pages := "1", 0; ; page = string(rune(page[0] + 1)) {
		_, e := call(t, v4, "GET", "/zones?per_page=1&page="+page, "tok", "")
		var p []struct{ ID, Name, Status string }
		json.Unmarshal(e.Result, &p)
		zs, pages = append(zs, p...), e.ResultInfo.TotalPages
		if int(page[0]-'0') >= pages {
			break
		}
	}
	if len(zs) != 2 || zs[0].Name != "b.test" || zs[1].Status != "active" {
		t.Fatalf("zones: %+v", zs)
	}
	_, e := call(t, v4, "GET", "/zones?name=cf.test", "tok", "")
	var one []struct{ ID, Name string }
	json.Unmarshal(e.Result, &one)
	if len(one) != 1 {
		t.Fatalf("by name: %s", e.Result)
	}
	id := one[0].ID

	// batch: the delete of the seeded apex and a post of the same value run delete first
	_, e = call(t, v4, "GET", "/zones/"+id+"/dns_records", "tok", "")
	var recs []record
	json.Unmarshal(e.Result, &recs)
	if len(recs) != 1 || recs[0].Type != "A" {
		t.Fatalf("records: %s", e.Result)
	}
	body := `{"deletes":[{"id":"` + recs[0].ID + `"}],"posts":[` +
		`{"name":"cf.test","type":"A","content":"203.0.113.1","ttl":1},` +
		`{"name":"app.cf.test","type":"A","content":"203.0.113.1","ttl":300,"proxied":true},` +
		`{"name":"direct.cf.test","type":"A","content":"203.0.113.1","ttl":1},` +
		`{"name":"cf.test","type":"MX","content":"mx.example.net","priority":20,"ttl":1}]}`
	if code, e := call(t, v4, "POST", "/zones/"+id+"/dns_records/batch", "tok", body); code != 200 || !e.Success {
		t.Fatalf("batch: %d %+v", code, e)
	}
	_, e = call(t, v4, "GET", "/zones/"+id+"/dns_records?per_page=100", "tok", "")
	recs = nil
	json.Unmarshal(e.Result, &recs)
	if len(recs) != 4 || recs[0].Name != "app.cf.test" && recs[1].Name != "app.cf.test" {
		t.Fatalf("after batch: %s", e.Result)
	}
	for _, c := range recs {
		if c.Name == "app.cf.test" && (!c.Proxied || c.TTL != 1) {
			t.Fatalf("proxied record: %+v", c)
		}
	}

	// resolver config: proxied name answers the edge, the others their own value
	conf := s.render()
	for _, want := range []string{"host-record=app.cf.test,127.0.0.1\n", "host-record=direct.cf.test,203.0.113.1\n", "mx-host=cf.test,mx.example.net,20\n"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("missing %q in\n%s", want, conf)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "dnsmasq.conf")); string(b) != conf {
		t.Fatal("dnsmasq.conf not written")
	}

	// test switches
	_, e = call(t, v4, "GET", "/zones/"+id+"/settings/ssl", "tok", "")
	if !strings.Contains(string(e.Result), `"strict"`) {
		t.Fatalf("ssl: %s", e.Result)
	}
	post := func(path string) int {
		resp, err := http.Post(api.URL+path, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if post("/test/ssl?zone=cf.test&mode=flexible") != 200 || post("/test/proxied?name=app.cf.test&proxied=false") != 200 {
		t.Fatal("switch refused")
	}
	if post("/test/proxied?name=nope.cf.test&proxied=true") != 404 {
		t.Fatal("unknown record accepted")
	}
	_, e = call(t, v4, "GET", "/zones/"+id+"/settings/ssl", "tok", "")
	if !strings.Contains(string(e.Result), `"flexible"`) || !strings.Contains(s.render(), "host-record=app.cf.test,203.0.113.1\n") {
		t.Fatalf("switches had no effect: %s", e.Result)
	}
}

func TestEdgeForwards(t *testing.T) {
	var gotHost, gotSNI, gotXFF string
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotXFF = r.Host, r.Header.Get("X-Forwarded-For")
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
	}))
	origin.StartTLS()
	defer origin.Close()
	_, port, _ := net.SplitHostPort(origin.Listener.Addr().String())

	s, err := newServer(t.TempDir(), "", []string{"cf.test"})
	if err != nil {
		t.Fatal(err)
	}
	s.edgeIP, s.originPort, s.fallback = "127.0.0.1", port, "127.0.0.1"
	pool := x509.NewCertPool()
	pool.AddCert(origin.Certificate())
	s.roots = func() (*x509.CertPool, error) { return pool, nil }
	edge := httptest.NewServer(s.edgeHandler())
	defer edge.Close()

	req, _ := http.NewRequest("GET", edge.URL+"/x", nil)
	req.Host = "127.0.0.1" // the test cert is for 127.0.0.1, so the name stands in
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || gotHost != "127.0.0.1" || gotSNI != "" && gotSNI != "127.0.0.1" {
		t.Fatalf("status %d host %q sni %q", resp.StatusCode, gotHost, gotSNI)
	}
	if gotXFF != "198.51.100.9, 127.0.0.1" {
		t.Fatalf("X-Forwarded-For %q", gotXFF)
	}
}

func TestAddressEndpoints(t *testing.T) {
	s, err := newServer(t.TempDir(), "", []string{"cf.test"})
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s.handler())
	defer api.Close()
	get := func(path string) (int, string) {
		resp, err := http.Get(api.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	set := func(q string) int {
		resp, err := http.Post(api.URL+"/test/address?"+q, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c, b := get("/ip"); c != 200 || b != defaultIP+"\n" {
		t.Fatalf("default /ip: %d %q", c, b)
	}
	if c, b := get("/cdn-cgi/trace"); c != 200 || !strings.Contains(b, "\nip="+defaultIP+"\n") {
		t.Fatalf("default trace: %d %q", c, b)
	}
	if set("ip=185.88.10.2&second=185.88.10.3") != 200 {
		t.Fatal("set")
	}
	if _, b := get("/cdn-cgi/trace"); !strings.Contains(b, "ip=185.88.10.2\n") {
		t.Errorf("trace: %q", b)
	}
	if _, b := get("/ip"); b != "185.88.10.3\n" {
		t.Errorf("ip: %q", b)
	}
	if set("ip=185.88.10.4") != 200 {
		t.Fatal("set one")
	}
	if _, b := get("/ip"); b != "185.88.10.4\n" {
		t.Errorf("second defaults to ip: %q", b)
	}
	if set("ip=nope") != http.StatusBadRequest {
		t.Error("bad address accepted")
	}
	set("ip=")
	for _, p := range []string{"/ip", "/cdn-cgi/trace"} {
		if c, _ := get(p); c != http.StatusServiceUnavailable {
			t.Errorf("%s with no address: %d", p, c)
		}
	}
}
