package adapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/cloudflare"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/namecheap"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

func manifest(jobs ...string) *extmanifest.Manifest {
	return &extmanifest.Manifest{
		Contract: 1, Name: "wire-test", Label: "Wire test", Hint: "A test connector.", Jobs: jobs,
		Setup: []extmanifest.Step{{Title: "Access", Hint: "Enter it.", Fields: []extmanifest.Field{
			{Name: "token", Label: "Token", Type: extmanifest.TypeSecret, Required: true},
			{Name: "note", Label: "Note", Type: extmanifest.TypeMultiline},
			{Name: "limit", Label: "Limit", Type: extmanifest.TypeNumber},
		}}},
		TileIngress: []extmanifest.TileIngress{{
			Name: "proxy", Label: "Wire proxy", Hint: "Behind it.", NeedsPublicIP: true, MaxDepth: 1,
			RecordOptions: map[string]string{"proxied": "true"},
		}},
	}
}

var full = manifest("dns", "tile_ingress")

// through is kind served and called back to back over a real HTTP server.
func through(t *testing.T, k connectors.Kind, m *extmanifest.Manifest) connectors.Kind {
	t.Helper()
	srv := httptest.NewServer(adapter.Serve(k))
	t.Cleanup(srv.Close)
	return adapter.NewKind("7", m, adapter.HTTPCaller(srv.Client(), srv.URL))
}

// direct is the same with no network: the handler called in memory.
func direct(h http.Handler) adapter.Caller {
	return func(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
		req := httptest.NewRequest(method, path, strings.NewReader(string(body))).WithContext(ctx)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes(), nil
	}
}

// canned is a connector that answers every question with one fixed reply.
func canned(status int, body string) adapter.Caller {
	return func(context.Context, string, string, []byte) (int, []byte, error) {
		return status, []byte(body), nil
	}
}

func connect(t *testing.T, k connectors.Kind, v map[string]string) connectors.Conn {
	t.Helper()
	c := k.New()
	if err := c.Setup(v); err != nil {
		t.Fatalf("setup: %v", err)
	}
	return c
}

func TestKindFromManifest(t *testing.T) {
	k := adapter.NewKind("abc", full, canned(200, "{}"))
	if k.Name() != "x-abc" || k.Label() != "Wire test" || k.Hint() != "A test connector." {
		t.Fatalf("kind %q %q %q", k.Name(), k.Label(), k.Hint())
	}
	st := k.Steps()
	if len(st) != 1 || st[0].Title != "Access" || st[0].Intro != "Enter it." || len(st[0].Fields) != 3 {
		t.Fatalf("steps %+v", st)
	}
	f := st[0].Fields
	if !f[0].Secret || f[0].Optional || !f[1].Multiline || !f[1].Optional || f[2].Secret || f[2].Multiline {
		t.Errorf("fields %+v", f)
	}
	if got := connectors.Caps(k); len(got) != 2 || got[0] != connectors.CapDNS || got[1] != connectors.CapTileIngress {
		t.Errorf("caps %v", got)
	}
	// capabilities come from the jobs, not the Go methods
	none := adapter.NewKind("n", manifest("panel_ui"), canned(200, "{}"))
	c := none.New()
	if len(connectors.Caps(none)) != 0 {
		t.Error("a panel_ui kind lists capabilities")
	}
	if _, ok := connectors.DNSOf(c); ok {
		t.Error("DNSOf says yes without the dns job")
	}
	if _, ok := connectors.TileIngressOf(c); ok {
		t.Error("TileIngressOf says yes without the job")
	}
	if _, ok := connectors.MailOf(full2(k)); ok {
		t.Error("mail offered")
	}
	for name, fn := range map[string]func(any) bool{
		"dns":     func(v any) bool { _, ok := connectors.DNSOf(v); return ok },
		"replace": func(v any) bool { _, ok := connectors.ReplaceOf(v); return ok },
		"ingress": func(v any) bool { _, ok := connectors.TileIngressOf(v); return ok },
		"facts":   func(v any) bool { _, ok := connectors.FactsOf(v); return ok },
		"valuer":  func(v any) bool { _, ok := connectors.ValuerOf(v); return ok },
	} {
		if !fn(k.New()) {
			t.Errorf("%s not offered", name)
		}
	}
	if _, ok := connectors.GitOf(k.New()); ok {
		t.Error("git offered")
	}
}

func full2(k connectors.Kind) any { return k.New() }

// Cloudflare through the wire: setup, zones, a proxied record round trip,
// replace, facts, trusted ranges, the field error of a bad token.
func TestCloudflareThroughTheWire(t *testing.T) {
	f := &cfFake{}
	cf := httptest.NewServer(f)
	defer cf.Close()
	k := through(t, cloudflare.Kind{Endpoint: cf.URL}, full)
	ctx := context.Background()

	bad := k.New()
	err := bad.Setup(map[string]string{"token": "nope"})
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "token" {
		t.Fatalf("bad token: %v", err)
	}
	if strings.Contains(fmt.Sprint(err), "nope") {
		t.Error("error holds the token")
	}

	c := connect(t, k, map[string]string{"token": cfToken})
	if c.Name() != "Cloudflare · Acme" {
		t.Errorf("name %q", c.Name())
	}
	// the settings round trip through JSON, as the store does it
	blob, err := json.Marshal(c)
	if err != nil || !strings.HasPrefix(string(blob), `{"name":"Cloudflare · Acme","settings":{`) || !strings.Contains(string(blob), cfToken) {
		t.Fatalf("settings %s %v", blob, err)
	}
	c2 := k.New()
	if err := json.Unmarshal(blob, c2); err != nil {
		t.Fatal(err)
	}
	if v, _ := connectors.ValuerOf(c2); v.Values()["token"] != cfToken {
		t.Errorf("values %v", v.Values())
	}
	d, _ := connectors.DNSOf(c2)
	zs, err := d.Zones(ctx)
	if err != nil || len(zs) != 1 || zs[0].Name != "example.com" || !zs[0].OurDNS {
		t.Fatalf("zones %v %v", zs, err)
	}
	rs, err := d.Get(ctx, "example.com")
	if err != nil || len(rs) != 3 {
		t.Fatalf("get %v %v", rs, err)
	}
	o, ok := rs[0].(connectors.OptRecord)
	if !ok || o.Options["proxied"] != "true" || o.Rec.Name != "app" || o.Rec.Type != "A" {
		t.Fatalf("proxied record %#v", rs[0])
	}
	if mx := rs[1].RR(); mx.Data != "10 mx.example.net" || mx.TTL != 300*time.Second {
		t.Fatalf("mx %#v", mx)
	}
	r, _ := connectors.ReplaceOf(c2)
	put := connectors.OptRecord{Rec: libdns.RR{Name: "new", Type: "A", Data: "203.0.113.7", TTL: 300 * time.Second}, Options: map[string]string{"proxied": "true"}}
	if err := r.Replace(ctx, "example.com", []libdns.Record{libdns.RR{Name: "old", Type: "A", Data: "203.0.113.9"}}, []libdns.Record{put}); err != nil {
		t.Fatal(err)
	}
	if len(f.batches) != 1 || !strings.Contains(fmt.Sprint(f.batches[0]), "new.example.com") || !strings.Contains(fmt.Sprint(f.batches[0]), "r3") {
		t.Fatalf("batches %v", f.batches)
	}
	if err := d.TakeOver(ctx, "example.com"); !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "a.ns.cloudflare.com") {
		t.Errorf("takeover %v", err)
	}
	fa, _ := connectors.FactsOf(c2)
	fs, err := fa.DomainFacts(ctx, "example.com")
	if err != nil || len(fs) != 1 || fs[0].Value != "Flexible" || fs[0].Warning == "" || !strings.HasPrefix(fs[0].LinkURL, "https://") {
		t.Fatalf("facts %v %v", fs, err)
	}
	ti, _ := connectors.TileIngressOf(c2)
	if in := ti.Ingresses(); len(in) != 1 || in[0].Name != "proxy" || in[0].MaxDepth != 1 || !in[0].NeedsPublicIP || in[0].Hint != "Behind it." {
		t.Errorf("ingresses %+v", in)
	}
	if ti.RecordOptions("proxy")["proxied"] != "true" || ti.RecordOptions("direct") != nil {
		t.Error("record options")
	}
	ps, err := ti.Trusted(ctx, "proxy")
	if err != nil || len(ps) != 2 || ps[0].String() != "198.51.100.0/24" {
		t.Errorf("trusted %v %v", ps, err)
	}
	if ps, err := ti.Trusted(ctx, "other"); ps != nil || err != nil {
		t.Errorf("an ingress the manifest does not list: %v %v", ps, err)
	}
	if err := c2.(interface{ Validate(context.Context) error }).Validate(ctx); err != nil {
		t.Errorf("validate %v", err)
	}
	f.revoke()
	if _, err := d.Zones(ctx); err == nil {
		t.Error("revoked token passed")
	} else if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "token" {
		t.Errorf("revoked token: %v", err)
	}
}

const cfToken = "tok-secret-123"

type cfFake struct {
	mu      sync.Mutex
	batches []map[string]any
	revoked bool
}

func (f *cfFake) revoke() { f.mu.Lock(); f.revoked = true; f.mu.Unlock() }

func (f *cfFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := func(code int, result any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": code == 200, "errors": []map[string]any{{"code": 9109, "message": "nope"}}, "result": result, "result_info": map[string]any{"page": 1, "total_pages": 1}})
	}
	if r.URL.Path == "/ips" {
		out(200, map[string]any{"ipv4_cidrs": []string{"198.51.100.0/24"}, "ipv6_cidrs": []string{"2001:db8::/32"}})
		return
	}
	if f.revoked || r.Header.Get("Authorization") != "Bearer "+cfToken {
		out(401, nil)
		return
	}
	zone := map[string]any{"id": "id0", "name": "example.com", "status": "active", "name_servers": []string{"a.ns.cloudflare.com", "b.ns.cloudflare.com"}, "account": map[string]any{"name": "Acme"}}
	switch r.URL.Path {
	case "/user/tokens/verify":
		out(200, map[string]any{"status": "active"})
	case "/zones":
		out(200, []any{zone})
	case "/zones/id0/dns_records":
		out(200, []any{
			map[string]any{"id": "r1", "name": "app.example.com", "type": "A", "content": "203.0.113.5", "ttl": 1, "proxied": true},
			map[string]any{"id": "r2", "name": "example.com", "type": "MX", "content": "mx.example.net", "priority": 10, "ttl": 300},
			map[string]any{"id": "r3", "name": "old.example.com", "type": "A", "content": "203.0.113.9", "ttl": 300},
		})
	case "/zones/id0/dns_records/batch":
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.batches = append(f.batches, b)
		out(200, map[string]any{})
	case "/zones/id0/settings/ssl":
		out(200, map[string]any{"id": "ssl", "value": "flexible"})
	default:
		out(404, nil)
	}
}

// Namecheap through the wire: the field errors of setup, zones, the
// numbered refusal on a record call, a record round trip.
func TestNamecheapThroughTheWire(t *testing.T) {
	var set []string
	nc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("Command") {
		case "namecheap.domains.getList":
			_, _ = w.Write([]byte(`<ApiResponse Status="OK"><Errors/><CommandResponse><DomainGetListResult><Domain Name="shop.co.uk" IsOurDNS="true"/></DomainGetListResult><Paging><TotalItems>1</TotalItems></Paging></CommandResponse></ApiResponse>`))
		case "namecheap.domains.dns.getHosts":
			if r.FormValue("SLD") == "gone" {
				_, _ = w.Write([]byte(`<ApiResponse Status="ERROR"><Errors><Error Number="2019166">Domain not found</Error></Errors></ApiResponse>`))
				return
			}
			_, _ = w.Write([]byte(`<ApiResponse Status="OK"><Errors/><CommandResponse><DomainDNSGetHostsResult Domain="shop.co.uk" EmailType="FWD" IsUsingOurDNS="true">` +
				`<host HostId="1" Name="@" Type="A" Address="109.148.70.232" MXPref="10" TTL="1799" IsActive="true"/></DomainDNSGetHostsResult></CommandResponse></ApiResponse>`))
		case "namecheap.domains.dns.setHosts":
			_ = r.ParseForm()
			for k, v := range r.PostForm {
				set = append(set, k+"="+v[0])
			}
			_, _ = w.Write([]byte(`<ApiResponse Status="OK"><Errors/><CommandResponse/></ApiResponse>`))
		}
	}))
	defer nc.Close()
	k := through(t, namecheap.Kind{Endpoint: nc.URL}, manifest("dns"))
	ctx := context.Background()

	err := k.New().Setup(map[string]string{"user": "", "key": "", "client_ip": "nope"})
	got := map[string]bool{}
	for _, v := range errs.Invalids(err) {
		got[v.Field] = true
	}
	if !got["user"] || !got["key"] || !got["client_ip"] {
		t.Fatalf("setup errors %v", err)
	}
	c := connect(t, k, map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"})
	if c.Name() != "Namecheap · u" {
		t.Errorf("name %q", c.Name())
	}
	if _, ok := connectors.TileIngressOf(c); ok {
		t.Error("tile ingress offered without the job")
	}
	d, _ := connectors.DNSOf(c)
	zs, err := d.Zones(ctx)
	if err != nil || len(zs) != 1 || zs[0].Name != "shop.co.uk" {
		t.Fatalf("zones %v %v", zs, err)
	}
	if _, err := d.Append(ctx, "shop.co.uk", []libdns.Record{libdns.RR{Name: "api", Type: "A", Data: "198.51.100.1", TTL: 300 * time.Second}}); err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(set, "|"); !strings.Contains(all, "Address2=198.51.100.1") || !strings.Contains(all, "TTL2=300") || !strings.Contains(all, "Address1=109.148.70.232") {
		t.Errorf("setHosts %s", all)
	}
	_, err = d.Get(ctx, "gone.dev")
	if !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "2019166") {
		t.Errorf("record error %v", err)
	}
	if _, ok := errs.IsInvalid(err); ok {
		t.Error("a plain refusal came back as a field error")
	}
}

// A Go kind whose connection has no Replace gets one from Serve.
type plainKind struct{ calls *[]string }

func (plainKind) Name() string             { return "plain" }
func (plainKind) Label() string            { return "Plain" }
func (plainKind) Hint() string             { return "" }
func (plainKind) Steps() []connectors.Step { return nil }
func (k plainKind) New() connectors.Conn   { return &plainConn{k.calls} }

type plainConn struct{ calls *[]string }

func (*plainConn) Setup(map[string]string) error { return nil }
func (*plainConn) Name() string                  { return "plain" }
func (*plainConn) Zones(context.Context) ([]connectors.Zone, error) {
	return nil, nil
}
func (*plainConn) Get(context.Context, string) ([]libdns.Record, error) { return nil, nil }
func (c *plainConn) Append(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	*c.calls = append(*c.calls, "append")
	return rs, nil
}
func (c *plainConn) Set(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	return rs, nil
}
func (c *plainConn) Delete(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	*c.calls = append(*c.calls, "delete")
	return rs, nil
}
func (*plainConn) TakeOver(context.Context, string) error { return nil }

func TestReplaceWithoutNativeReplace(t *testing.T) {
	var calls []string
	k := adapter.NewKind("p", manifest("dns"), direct(adapter.Serve(plainKind{&calls})))
	c := connect(t, k, nil)
	r, _ := connectors.ReplaceOf(c)
	err := r.Replace(context.Background(), "example.com",
		[]libdns.Record{libdns.RR{Name: "a", Type: "A", Data: "1.1.1.1"}}, []libdns.Record{libdns.RR{Name: "b", Type: "A", Data: "2.2.2.2"}})
	if err != nil || strings.Join(calls, ",") != "delete,append" {
		t.Errorf("%v %v", calls, err)
	}
	// a bad record is refused on the connector's side too
	err = r.Replace(context.Background(), "example.com", nil, []libdns.Record{libdns.RR{Name: "b", Type: "WAT", Data: "x"}})
	if _, ok := errs.IsInvalid(err); !ok {
		t.Errorf("unknown type to the connector: %v", err)
	}
}

// Each error kind of the wire maps to the type the built in kinds return.
func TestErrorKinds(t *testing.T) {
	zones := func(body string, status int) error {
		k := adapter.NewKind("e", full, canned(status, body))
		_, err := connectors.Kind(k).New().(connectors.DNS).Zones(context.Background())
		return err
	}
	err := zones(`{"error":{"kind":"invalid","fields":[{"field":"token","message":"Wrong token"},{"field":"zone","message":"Bad zone"}]}}`, 400)
	if v := errs.Invalids(err); len(v) != 2 || v[0].Field != "token" || v[1].Msg != "Bad zone" {
		t.Errorf("invalid: %v", err)
	}
	err = zones(`{"error":{"kind":"refused","message":"The zone is locked."}}`, 403)
	if !errors.Is(err, errs.ErrRefused) || adapter.IsRetry(err) || !strings.Contains(err.Error(), "Wire test") || !strings.Contains(err.Error(), "locked") {
		t.Errorf("refused: %v", err)
	}
	err = zones(`{"error":{"kind":"retry","message":"Rate limited."}}`, 503)
	if !errors.Is(err, errs.ErrRefused) || !adapter.IsRetry(err) || !strings.Contains(err.Error(), "Rate limited") {
		t.Errorf("retry: %v", err)
	}
	for name, tc := range map[string]struct {
		status int
		body   string
		retry  bool
	}{
		"bare 503":        {503, "", true},
		"bare 429":        {429, "busy", true},
		"bare 500":        {500, "<html>boom</html>", false},
		"unknown kind":    {400, `{"error":{"kind":"weird"}}`, false},
		"invalid no name": {400, `{"error":{"kind":"invalid"}}`, false},
		"extra field":     {403, `{"error":{"kind":"refused","message":"x","stack":"secret"}}`, false},
	} {
		err := zones(tc.body, tc.status)
		if err == nil || !errors.Is(err, errs.ErrRefused) || adapter.IsRetry(err) != tc.retry || !strings.Contains(err.Error(), "Wire test") {
			t.Errorf("%s: %v", name, err)
		}
		if _, ok := errs.IsInvalid(err); ok {
			t.Errorf("%s: read as a field error", name)
		}
	}
}

// Every malformed or hostile answer is a refusal naming the connector.
func TestMalformedAnswers(t *testing.T) {
	big := strings.Repeat("x", adapter.MaxBody)
	rec := func(name, typ, data string) string {
		return fmt.Sprintf(`{"records":[{"name":%q,"type":%q,"ttl":300,"data":%q}]}`, name, typ, data)
	}
	for name, body := range map[string]string{
		"not json":          `<html>`,
		"empty":             ``,
		"unknown field":     `{"records":[],"extra":1}`,
		"wrong shape":       `{"records":"nope"}`,
		"trailing data":     `{"records":[]} {"records":[]}`,
		"oversized":         `{"records":[],"pad":"` + big + `"}`,
		"unknown type":      rec("a", "WAT", "1"),
		"lower case type":   rec("a", "a", "1"),
		"bad name":          rec("a b", "A", "1.1.1.1"),
		"name with newline": rec("a\nb", "A", "1.1.1.1"),
		"long name":         rec(strings.Repeat("a", 300), "A", "1.1.1.1"),
		"negative ttl":      `{"records":[{"name":"a","type":"A","ttl":-5,"data":"1"}]}`,
		"huge ttl":          `{"records":[{"name":"a","type":"A","ttl":99999999999,"data":"1"}]}`,
		"control in data":   rec("a", "TXT", "x\x01y"),
		"too many records":  `{"records":[` + strings.Repeat(`{"name":"a","type":"A","ttl":1,"data":"1"},`, 20001) + `{"name":"a","type":"A","ttl":1,"data":"1"}]}`,
	} {
		k := adapter.NewKind("m", full, canned(200, body))
		rs, err := k.New().(connectors.DNS).Get(context.Background(), "example.com")
		if err == nil || rs != nil || !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "Wire test") {
			t.Errorf("%s: %v %v", name, rs, err)
		}
	}
	// the zone, trusted and fact answers too
	for name, tc := range map[string]struct {
		body string
		do   func(connectors.Conn) error
	}{
		"bad zone name": {`{"zones":[{"name":"a b","our_dns":true}]}`, func(c connectors.Conn) error { _, e := c.(connectors.DNS).Zones(context.Background()); return e }},
		"bad prefix": {`{"ranges":["10.0.0.0/8","not-a-range"]}`, func(c connectors.Conn) error {
			_, e := c.(connectors.TileIngress).Trusted(context.Background(), "proxy")
			return e
		}},
		"bare address": {`{"ranges":["10.0.0.1"]}`, func(c connectors.Conn) error {
			_, e := c.(connectors.TileIngress).Trusted(context.Background(), "proxy")
			return e
		}},
		"script link": {`{"facts":[{"label":"x","value":"y","link_label":"go","link_url":"javascript:alert(1)"}]}`, func(c connectors.Conn) error {
			_, e := c.(connectors.DomainFacts).DomainFacts(context.Background(), "a.com")
			return e
		}},
		"empty label": {`{"facts":[{"label":"","value":"y"}]}`, func(c connectors.Conn) error {
			_, e := c.(connectors.DomainFacts).DomainFacts(context.Background(), "a.com")
			return e
		}},
	} {
		c := adapter.NewKind("m", full, canned(200, tc.body)).New()
		if err := tc.do(c); err == nil || !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "Wire test") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// setup that returns no settings object keeps nothing
	c := adapter.NewKind("m", full, canned(200, `{"settings":"x","name":"n"}`)).New()
	if err := c.Setup(nil); err == nil || !strings.Contains(err.Error(), "Wire test") {
		t.Errorf("setup %v", err)
	}
	// and a bad settings blob does not load
	for _, bad := range []string{`[1]`, `{"token":"t"}`, `{"name":"n","settings":[1]}`, `{"name":"n","settings":{},"x":1}`, `{"name":"n"}`} {
		if err := json.Unmarshal([]byte(bad), c); err == nil {
			t.Errorf("%s loaded as stored settings", bad)
		}
	}
}

// A good prefix list comes back masked, with the connector's own warning
// as an error alongside.
func TestTrustedWarning(t *testing.T) {
	c := adapter.NewKind("m", full, canned(200, `{"ranges":["198.51.100.7/24"],"warning":"List is stale."}`)).New()
	ps, err := c.(connectors.TileIngress).Trusted(context.Background(), "proxy")
	if len(ps) != 1 || ps[0].String() != "198.51.100.0/24" || err == nil || !strings.Contains(err.Error(), "stale") {
		t.Errorf("%v %v", ps, err)
	}
}

// A connector that does not answer in time, or is not there, is a retry;
// the deadline is the caller's own context at most.
func TestDeadlines(t *testing.T) {
	hang := func(ctx context.Context, _, _ string, _ []byte) (int, []byte, error) {
		<-ctx.Done()
		return 0, nil, ctx.Err()
	}
	k := adapter.NewKind("t", full, hang)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := k.New().(connectors.DNS).Zones(ctx)
	if !adapter.IsRetry(err) || time.Since(start) > 2*time.Second || !strings.Contains(err.Error(), "in time") {
		t.Errorf("timeout %v after %v", err, time.Since(start))
	}
	// a caller that ignores its context cannot hold the question past it
	stuck := make(chan struct{})
	defer close(stuck)
	k = adapter.NewKind("t", full, func(context.Context, string, string, []byte) (int, []byte, error) {
		<-stuck
		return 200, []byte(`{"zones":[]}`), nil
	})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	start = time.Now()
	if _, err := k.New().(connectors.DNS).Zones(ctx2); !adapter.IsRetry(err) || time.Since(start) > 2*time.Second {
		t.Errorf("stuck caller: %v after %v", err, time.Since(start))
	}
	k = adapter.NewKind("t", full, func(context.Context, string, string, []byte) (int, []byte, error) {
		return 0, nil, errors.New("dial tcp 10.0.0.9:8080: connection refused")
	})
	_, err = k.New().(connectors.DNS).Zones(context.Background())
	if !adapter.IsRetry(err) || strings.Contains(err.Error(), "10.0.0.9") {
		t.Errorf("unreachable: %v", err)
	}
}

// Reads wait up to 10 seconds and writes up to 30, read from the context
// the caller sees.
func TestDeadlineLengths(t *testing.T) {
	var got = map[string]time.Duration{}
	k := adapter.NewKind("t", full, func(ctx context.Context, _, path string, _ []byte) (int, []byte, error) {
		dl, _ := ctx.Deadline()
		got[path] = time.Until(dl)
		return 200, []byte(`{"records":[]}`), nil
	})
	c := k.New().(connectors.DNS)
	_, _ = c.Get(context.Background(), "a.com")
	_, _ = c.Append(context.Background(), "a.com", nil)
	if g := got[adapter.PathGet]; g < 9*time.Second || g > 10*time.Second {
		t.Errorf("read deadline %v", g)
	}
	if g := got[adapter.PathAppend]; g < 29*time.Second || g > 30*time.Second {
		t.Errorf("write deadline %v", g)
	}
}

// Serve caps what it reads, refuses what it does not know and never panics.
func TestServeLimits(t *testing.T) {
	var calls []string
	h := adapter.Serve(plainKind{&calls})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	if r := do("GET", adapter.Health, ""); r.Code != 200 {
		t.Errorf("healthz %d", r.Code)
	}
	if r := do("GET", adapter.PathZones, ""); r.Code != 405 {
		t.Errorf("get a question %d", r.Code)
	}
	if r := do("POST", "/v1/nope", "{}"); r.Code != 404 {
		t.Errorf("unknown path %d", r.Code)
	}
	if r := do("POST", adapter.PathZones, "{nope"); r.Code != 400 {
		t.Errorf("bad json %d", r.Code)
	}
	if r := do("POST", adapter.PathZones, `{"settings":[1]}`); r.Code != 400 {
		t.Errorf("bad settings %d", r.Code)
	}
	if r := do("POST", adapter.PathGet, `{"zone":"a b"}`); r.Code != 400 || !strings.Contains(r.Body.String(), `"invalid"`) {
		t.Errorf("bad zone %d %s", r.Code, r.Body)
	}
	if r := do("POST", adapter.PathAppend, `{"settings":{},"records":"`+strings.Repeat("x", adapter.MaxBody)+`"}`); r.Code != 413 {
		t.Errorf("oversized body %d", r.Code)
	}
}

// The wire as documented: one request and its answer, byte for byte.
func TestWireShape(t *testing.T) {
	var gotPath, gotBody, gotMethod string
	k := adapter.NewKind("w", full, func(_ context.Context, method, path string, body []byte) (int, []byte, error) {
		gotMethod, gotPath, gotBody = method, path, string(body)
		return 200, []byte(`{"records":[{"name":"app","type":"A","ttl":300,"data":"203.0.113.5","options":{"proxied":"true"}}]}`), nil
	})
	c := k.New()
	if err := json.Unmarshal([]byte(`{"name":"N","settings":{"token":"t"}}`), c); err != nil {
		t.Fatal(err)
	}
	rs, err := c.(connectors.DNS).Append(context.Background(), "example.com", []libdns.Record{libdns.RR{Name: "app", Type: "A", Data: "203.0.113.5", TTL: 300 * time.Second}})
	want := `{"settings":{"token":"t"},"zone":"example.com","records":[{"name":"app","type":"A","ttl":300,"data":"203.0.113.5"}]}`
	if err != nil || gotMethod != "POST" || gotPath != "/v1/dns/append" || gotBody != want {
		t.Errorf("%v %s %s %s", err, gotMethod, gotPath, gotBody)
	}
	if o, ok := rs[0].(connectors.OptRecord); !ok || o.Options["proxied"] != "true" {
		t.Errorf("answer %#v", rs)
	}
}

// Name never asks the connector: it is the stored name, else the label.
func TestNameMakesNoCall(t *testing.T) {
	k := adapter.NewKind("n", full, func(context.Context, string, string, []byte) (int, []byte, error) {
		t.Error("Name made a call")
		return 0, nil, errors.New("no")
	})
	c := k.New()
	if c.Name() != "Wire test" {
		t.Errorf("empty name %q", c.Name())
	}
	if err := json.Unmarshal([]byte(`{"name":"Acme\nCo","settings":{}}`), c); err != nil || c.Name() != "Acme Co" {
		t.Errorf("stored name %q %v", c.Name(), err)
	}
}

func trustedOf(body string) error {
	c := adapter.NewKind("m", full, canned(200, `{"ranges":`+body+`}`)).New()
	_, err := c.(connectors.TileIngress).Trusted(context.Background(), "proxy")
	return err
}

// Every kind of range that must never be a proxy refuses the whole answer,
// naming the connector.
func TestTrustedRefusesUnsafeRanges(t *testing.T) {
	for _, p := range []string{
		"10.1.0.0/16", "172.16.0.0/12", "172.0.0.0/8", "192.168.1.0/24", "127.0.0.1/32", "169.254.0.0/16",
		"100.64.0.0/10", "100.100.0.0/16", "224.0.0.0/24", "0.0.0.0/8", "::ffff:203.0.113.1/128",
		"::1/128", "fe80::/64", "fd00::/8", "ff02::/16", "::/128", "4.0.0.0/7", "2000::/15",
		"8.0.0.0/11", "2600::/23", "fec0::/10", "64:ff9b::/96", "64:ff9b::1/128", "2002::/16", "2002:cb00::/32",
	} {
		err := trustedOf(`["198.51.100.0/24","` + p + `"]`)
		if err == nil || !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "Wire test") {
			t.Errorf("%s: %v", p, err)
		}
	}
	if err := trustedOf(`["8.0.0.0/12","2600::/24","203.0.113.0/24"]`); err != nil {
		t.Errorf("good ranges refused: %v", err)
	}
	many := strings.Repeat(`"203.0.113.0/24",`, 200) + `"203.0.113.0/24"`
	if err := trustedOf("[" + many + "]"); err == nil {
		t.Error("201 ranges passed")
	}
	if err := trustedOf("[" + many[:len(many)-len(`,"203.0.113.0/24"`)] + "]"); err != nil {
		t.Errorf("200 ranges refused: %v", err)
	}
}

// Many ranges that each pass together cover too much of the internet.
func TestTrustedRefusesTooManyAddresses(t *testing.T) {
	var ps []string
	for i := 16; i < 16+9; i++ {
		ps = append(ps, `"`+strconv.Itoa(i)+`.0.0.0/12"`)
	}
	// 9 x /12 = 9 x 2^20 addresses, under the cap
	if err := trustedOf("[" + strings.Join(ps, ",") + "]"); err != nil {
		t.Errorf("9 /12 refused: %v", err)
	}
	for i := 32; i < 32+8; i++ {
		ps = append(ps, `"`+strconv.Itoa(i)+`.0.0.0/12"`)
	}
	// 17 x 2^20 is over 2^24
	if err := trustedOf("[" + strings.Join(ps, ",") + "]"); err == nil {
		t.Error("17 /12 ranges passed")
	}
}

// One call serves many builds, a failure is remembered, and the last good
// list comes back with it; another connection of the same kind has its own.
func TestTrustedIsCached(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	call := func(_ context.Context, _, _ string, _ []byte) (int, []byte, error) {
		calls.Add(1)
		if fail.Load() {
			return 503, []byte(`{"error":{"kind":"retry","message":"down"}}`), nil
		}
		return 200, []byte(`{"ranges":["198.51.100.0/24"]}`), nil
	}
	k := adapter.NewKind("m", full, call)
	c := k.New()
	for range 5 {
		if ps, err := c.(connectors.TileIngress).Trusted(context.Background(), "proxy"); err != nil || len(ps) != 1 {
			t.Fatalf("%v %v", ps, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("%d calls for 5 builds", calls.Load())
	}
	other := k.New()
	if err := json.Unmarshal([]byte(`{"name":"b","settings":{"a":1}}`), other); err != nil {
		t.Fatal(err)
	}
	_, _ = other.(connectors.TileIngress).Trusted(context.Background(), "proxy")
	if calls.Load() != 2 {
		t.Errorf("a second connection shared the first one's cache: %d calls", calls.Load())
	}
	// failure on a connection with no good list: no ranges, then remembered briefly
	fail.Store(true)
	third := k.New()
	if err := json.Unmarshal([]byte(`{"name":"c","settings":{"a":2}}`), third); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if ps, err := third.(connectors.TileIngress).Trusted(context.Background(), "proxy"); err == nil || ps != nil {
			t.Fatalf("%v %v", ps, err)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("failure not remembered: %d calls", calls.Load())
	}
	// another kind (an install) never shares the cache
	k2 := adapter.NewKind("n", full, call)
	fail.Store(false)
	_, _ = k2.New().(connectors.TileIngress).Trusted(context.Background(), "proxy")
	if calls.Load() != 4 {
		t.Errorf("another install shared the cache: %d calls", calls.Load())
	}
}

// With a good list, a failure is remembered and the list comes back with it;
// a new kind given the old one's lists starts with them.
func TestTrustedFailureAfterGoodListAndCarry(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	call := func(_ context.Context, _, _ string, _ []byte) (int, []byte, error) {
		calls.Add(1)
		if fail.Load() {
			return 503, []byte(`{"error":{"kind":"retry","message":"down"}}`), nil
		}
		return 200, []byte(`{"ranges":["198.51.100.0/24"]}`), nil
	}
	old := adapter.NewKind("m", full, call)
	if ps, err := old.New().(connectors.TileIngress).Trusted(context.Background(), "proxy"); err != nil || len(ps) != 1 {
		t.Fatalf("%v %v", ps, err)
	}
	fail.Store(true)
	nk := adapter.NewKind("m", full, call)
	adapter.Carry(nk, old)
	before := calls.Load()
	if ps, err := nk.New().(connectors.TileIngress).Trusted(context.Background(), "proxy"); err != nil || len(ps) != 1 {
		t.Fatalf("carried list not used: %v %v", ps, err)
	}
	if calls.Load() != before {
		t.Errorf("the carried list was asked for again")
	}
	defer adapter.SetNoListRetry(20 * time.Millisecond)()
	empty := adapter.NewKind("m", full, call).New().(connectors.TileIngress)
	_, _ = empty.Trusted(context.Background(), "proxy")
	_, _ = empty.Trusted(context.Background(), "proxy")
	if calls.Load() != before+1 {
		t.Errorf("a failure with no list was not remembered: %d calls", calls.Load()-before)
	}
	time.Sleep(40 * time.Millisecond)
	_, _ = empty.Trusted(context.Background(), "proxy")
	if calls.Load() != before+2 {
		t.Errorf("a failure with no list was remembered too long: %d calls", calls.Load()-before)
	}
}

// A good list is kept for a time and then asked for again: a connector that
// fails after that gives the old list back with the failure.
func TestTrustedGoodListExpires(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	call := func(_ context.Context, _, _ string, _ []byte) (int, []byte, error) {
		calls.Add(1)
		if fail.Load() {
			return 503, []byte(`{"error":{"kind":"retry","message":"down"}}`), nil
		}
		return 200, []byte(`{"ranges":["198.51.100.0/24"]}`), nil
	}
	defer adapter.SetKeep(30 * time.Millisecond)()
	c := adapter.NewKind("m", full, call).New().(connectors.TileIngress)
	if ps, err := c.Trusted(context.Background(), "proxy"); err != nil || len(ps) != 1 {
		t.Fatalf("%v %v", ps, err)
	}
	fail.Store(true)
	if ps, err := c.Trusted(context.Background(), "proxy"); err != nil || len(ps) != 1 || calls.Load() != 1 {
		t.Fatalf("a fresh list was asked for again: %v %v after %d calls", ps, err, calls.Load())
	}
	time.Sleep(60 * time.Millisecond)
	ps, err := c.Trusted(context.Background(), "proxy")
	if err == nil || len(ps) != 1 || calls.Load() != 2 {
		t.Fatalf("an expired list was not asked for again: %v %v after %d calls", ps, err, calls.Load())
	}
	fail.Store(false)
	if _, err := c.Trusted(context.Background(), "proxy"); err == nil || calls.Load() != 2 {
		t.Fatalf("the failure was not remembered after the good list expired: %v after %d calls", err, calls.Load())
	}
}

// A record name in an answer is inside the zone: relative, or absolute under
// it (made relative); anything else is refused naming the connector.
func TestRecordNamesInsideTheZone(t *testing.T) {
	get := func(name string) ([]libdns.Record, error) {
		body := `{"records":[{"name":"` + name + `","type":"A","ttl":1,"data":"1.1.1.1"}]}`
		return adapter.NewKind("m", full, canned(200, body)).New().(connectors.DNS).Get(context.Background(), "example.com")
	}
	for in, want := range map[string]string{
		"@": "@", "": "@", "app": "app", "a.b": "a.b", "*": "*", "*.app": "*.app", "_acme-challenge.app": "_acme-challenge.app",
		"app.example.com": "app", "a.b.EXAMPLE.com": "a.b",
	} {
		rs, err := get(in)
		if err != nil || len(rs) != 1 || rs[0].RR().Name != want {
			t.Errorf("%q: %v %v", in, rs, err)
		}
	}
	for _, bad := range []string{"a..b", ".a", "a.", "app.example.org.", "a.*", "*a", "a*.b", "example.com.", strings.Repeat("a", 64) + ".b", "a b"} {
		if rs, err := get(bad); err == nil || rs != nil || !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "Wire test") {
			t.Errorf("%q passed: %v %v", bad, rs, err)
		}
	}
}

// An answer that is not a JSON object (null, a list, a string) is refused, so
// a write cannot look acknowledged by one.
func TestNonObjectAnswersRefused(t *testing.T) {
	for _, body := range []string{"null", "[]", `"ok"`, "1", "true"} {
		err := adapter.NewKind("m", full, canned(200, body)).New().(connectors.ReplaceDNS).Replace(context.Background(), "example.com", nil, nil)
		if err == nil || !errors.Is(err, errs.ErrRefused) || !strings.Contains(err.Error(), "Wire test") {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// Format characters and line separators never reach a message or a label.
func TestCleanStripsFormatCharacters(t *testing.T) {
	c := adapter.NewKind("m", full, canned(200, `{"ranges":["198.51.100.0/24"],"warning":"a\u202eb\u200bc\u2028d\u2029e\nf"}`)).New()
	_, err := c.(connectors.TileIngress).Trusted(context.Background(), "proxy")
	if err == nil || !strings.HasSuffix(err.Error(), ": abcde f") {
		t.Errorf("%q", err)
	}
}

// A connection's settings are at most 64 KB, from setup and from the store.
func TestSettingsAreCapped(t *testing.T) {
	pad := func(n int) string { return `{"k":"` + strings.Repeat("a", n) + `"}` }
	ok := pad(60 << 10)
	big := pad(65 << 10)
	c := adapter.NewKind("m", full, canned(200, `{"settings":`+ok+`,"name":"x"}`)).New()
	if err := c.Setup(nil); err != nil {
		t.Fatalf("60 KB refused: %v", err)
	}
	c = adapter.NewKind("m", full, canned(200, `{"settings":`+big+`,"name":"x"}`)).New()
	if err := c.Setup(nil); err == nil || !strings.Contains(err.Error(), "Wire test") {
		t.Fatalf("65 KB passed: %v", err)
	}
	k := adapter.NewKind("m", full, canned(200, "{}"))
	if err := json.Unmarshal([]byte(`{"name":"x","settings":`+ok+`}`), k.New()); err != nil {
		t.Fatalf("stored 60 KB refused: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"name":"x","settings":`+big+`}`), k.New()); err == nil {
		t.Fatal("stored 65 KB passed")
	}
}

// A zone or record name with a trailing dot or capitals (the proxy's libdns
// module names zones "example.com.") is sent to the connector without them,
// on every call, as the built in kinds treat it at their own edge.
func TestNamesAreNormalisedOnTheWire(t *testing.T) {
	var sent []string
	call := func(_ context.Context, _ string, path string, body []byte) (int, []byte, error) {
		sent = append(sent, path+" "+string(body))
		switch path {
		case adapter.PathFacts:
			return 200, []byte(`{"facts":[]}`), nil
		case adapter.PathReplace, adapter.PathTakeover:
			return 200, []byte(`{}`), nil
		}
		return 200, []byte(`{"records":[]}`), nil
	}
	c := adapter.NewKind("n", full, call).New()
	ctx := context.Background()
	rs := []libdns.Record{libdns.RR{Name: "_Acme-Challenge.", Type: "TXT", Data: "x"}}
	d := c.(connectors.DNS)
	_, _ = d.Get(ctx, "Example.COM.")
	_, _ = d.Append(ctx, "Example.COM.", rs)
	_, _ = d.Set(ctx, "Example.COM.", rs)
	_, _ = d.Delete(ctx, "Example.COM.", rs)
	r, _ := connectors.ReplaceOf(c)
	_ = r.Replace(ctx, "Example.COM.", rs, rs)
	_ = d.TakeOver(ctx, "Example.COM.")
	f, _ := connectors.FactsOf(c)
	_, _ = f.DomainFacts(ctx, "Example.COM.")
	if len(sent) != 7 {
		t.Fatalf("%d calls, want 7: %v", len(sent), sent)
	}
	for _, s := range sent {
		if !strings.Contains(s, `"zone":"example.com"`) || strings.Contains(s, "Example") || strings.Contains(s, `."`) {
			t.Errorf("not normalised: %s", s)
		}
		if strings.Contains(s, `"name"`) && !strings.Contains(s, `"name":"_acme-challenge"`) {
			t.Errorf("record name not normalised: %s", s)
		}
	}
}

// A connector that spells a zone with capitals or a final dot is listed as
// stackr stores and asks for it, so the zone it lists can be managed.
func TestZonesAreNormalised(t *testing.T) {
	k := adapter.NewKind("m", full, canned(200, `{"zones":[{"name":"Example.COM.","our_dns":true}]}`))
	zs, err := k.New().(connectors.DNS).Zones(context.Background())
	if err != nil || len(zs) != 1 || zs[0].Name != "example.com" || !zs[0].OurDNS {
		t.Errorf("zones %v %v", zs, err)
	}
}

// A caller that gave up is not a connector failure: the next build asks again.
func TestTrustedCallerGivingUpIsNotRemembered(t *testing.T) {
	var calls atomic.Int32
	call := func(ctx context.Context, _, _ string, _ []byte) (int, []byte, error) {
		calls.Add(1)
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		return 200, []byte(`{"ranges":["198.51.100.0/24"]}`), nil
	}
	c := adapter.NewKind("m", full, call).New().(connectors.TileIngress)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Trusted(gone, "proxy"); err == nil {
		t.Fatal("a cancelled caller got an answer")
	}
	if ps, err := c.Trusted(context.Background(), "proxy"); err != nil || len(ps) != 1 {
		t.Fatalf("the caller's failure was remembered: %v %v after %d calls", ps, err, calls.Load())
	}
}

// The cap is checked on the form that is stored: & < > are six bytes each
// once marshalled, so settings that fit raw can be too big to read back.
func TestSettingsCapCountsEscapedBytes(t *testing.T) {
	settings := func(n int) string { return `{"k":"` + strings.Repeat("&", n) + `"}` }
	c := adapter.NewKind("m", full, canned(200, `{"settings":`+settings(11000)+`,"name":"x"}`)).New()
	if err := c.Setup(nil); err == nil || !strings.Contains(err.Error(), "Wire test") {
		t.Fatalf("settings that store over the cap passed: %v", err)
	}
	c = adapter.NewKind("m", full, canned(200, `{"settings":`+settings(10000)+`,"name":"x"}`)).New()
	if err := c.Setup(nil); err != nil {
		t.Fatalf("settings that fit were refused: %v", err)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, adapter.NewKind("m", full, canned(200, "{}")).New()); err != nil {
		t.Fatalf("what setup accepted does not read back: %v", err)
	}
}

// With no good list, a connector that could not be reached is asked again
// soon; one that was reached and failed is remembered for the long time.
func TestTrustedUnreachableIsRememberedBriefly(t *testing.T) {
	defer adapter.SetNoListRetry(time.Hour)()
	defer adapter.SetDownRetry(20 * time.Millisecond)()
	var calls atomic.Int32
	var down atomic.Bool
	down.Store(true)
	call := func(_ context.Context, _, _ string, _ []byte) (int, []byte, error) {
		calls.Add(1)
		if down.Load() {
			return 0, nil, errors.New("node unreachable")
		}
		return 503, []byte(`{"error":{"kind":"retry","message":"busy"}}`), nil
	}
	c := adapter.NewKind("m", full, call).New().(connectors.TileIngress)
	_, _ = c.Trusted(context.Background(), "proxy")
	_, _ = c.Trusted(context.Background(), "proxy")
	if calls.Load() != 1 {
		t.Fatalf("an unreachable connector was not remembered: %d calls", calls.Load())
	}
	time.Sleep(40 * time.Millisecond)
	_, _ = c.Trusted(context.Background(), "proxy")
	if calls.Load() != 2 {
		t.Errorf("an unreachable connector was remembered too long: %d calls", calls.Load())
	}
	down.Store(false) // reached, and it answered with a failure
	time.Sleep(40 * time.Millisecond)
	for range 3 {
		_, _ = c.Trusted(context.Background(), "proxy")
	}
	if calls.Load() != 3 {
		t.Errorf("an answered failure was not remembered for the long time: %d calls", calls.Load())
	}
}

// An ingress only kind (no dns job) offers its ingress, and a private entry
// says so and never asks the connector for proxy ranges.
func TestIngressWithoutDNS(t *testing.T) {
	no := false
	m := manifest("tile_ingress")
	m.TileIngress = []extmanifest.TileIngress{{Name: "tailscale", Label: "Tailscale", PublicRecords: &no}}
	k := adapter.NewKind("t", m, canned(500, "{}"))
	c := k.New()
	if _, ok := connectors.DNSOf(c); ok {
		t.Error("DNSOf says yes without the dns job")
	}
	ti, ok := connectors.TileIngressOf(c)
	if !ok {
		t.Fatal("TileIngressOf says no without the dns job")
	}
	if got := ti.Ingresses(); len(got) != 1 || !got[0].Private || got[0].Name != "tailscale" {
		t.Errorf("ingresses = %+v", got)
	}
	if ps, err := ti.Trusted(context.Background(), "tailscale"); ps != nil || err != nil {
		t.Errorf("trusted = %v %v, want none and no call", ps, err)
	}
	if got := connectors.Caps(k); len(got) != 1 || got[0] != connectors.CapTileIngress {
		t.Errorf("caps = %v", got)
	}
}

// The manifest's form keys reach the form field and the step.
func TestKindCarriesFormShape(t *testing.T) {
	m := manifest("dns")
	m.Setup = []extmanifest.Step{{Title: "Join", Busy: "Joining...",
		Guides: []extmanifest.Guide{{Title: "G", Steps: []string{"One."}, Code: []string{"x {tag|tag:a}"}}},
		Fields: []extmanifest.Field{
			{Name: "mode", Label: "Mode", Type: extmanifest.TypeChoice, Required: true, Choices: []string{"a", "b"}, ChoiceLabels: map[string]string{"a": "Alpha"}},
			{Name: "tag", Label: "Tag", Type: extmanifest.TypeText, Pattern: "^tag:", Message: "Starts with tag:."},
			{Name: "again", Label: "Again", Type: extmanifest.TypeSwitch, EditOnly: true},
		}}}
	st := adapter.NewKind("p", m, canned(200, "{}")).Steps()[0]
	f := st.Fields
	if st.Busy != "Joining..." || st.Guides[0].Code[0] != "x {tag|tag:a}" || f[0].ChoiceLabels["a"] != "Alpha" ||
		f[1].Pattern != "^tag:" || f[1].Message != "Starts with tag:." || !f[2].EditOnly || f[1].EditOnly {
		t.Fatalf("step = %+v", st)
	}
}
