package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// domain set on another flag sends the saved tile ingress back; the flag
// changes it; the managed domain verb reaches both levels.
func TestTileIngressFlags(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		sent = append(sent, req.Method+" "+req.URL.Path+" "+string(b))
		if req.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[{"id":"d1","host":"a.io","path":"","container_port":0,"https":true,"force_https":true,"redirect_to":"","tile_ingress":"proxy"}]`)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	at := " --stack shop --env dev --tile api"
	const put = "PUT /api/v1/orgs/acme/stacks/shop/envs/dev/tiles/api/domains/d1 "
	for _, c := range []struct{ args, want string }{
		{"tile domain set a.io --path /x" + at, put + `{"force_https":true,"host":"a.io","https":true,"path":"/x","port":0,"redirect_to":"","tile_ingress":"proxy"}`},
		{"tile domain set a.io --tile-ingress direct" + at, put + `{"force_https":true,"host":"a.io","https":true,"path":"","port":0,"redirect_to":"","tile_ingress":"direct"}`},
		{"server connectors tile-ingress c1 acme.dev proxy", `PUT /api/v1/admin/dns-connectors/c1/domains/acme.dev/tile-ingress {"tile_ingress":"proxy"}`},
		{"org connectors tile-ingress c1 acme.dev direct", `PUT /api/v1/orgs/acme/dns-connectors/c1/domains/acme.dev/tile-ingress {"tile_ingress":"direct"}`},
	} {
		sent = nil
		if code, _, errw := cli(t, strings.Fields(c.args)...); code != 0 {
			t.Errorf("%s = %d %s", c.args, code, errw)
			continue
		}
		if len(sent) == 0 || sent[len(sent)-1] != c.want {
			t.Errorf("%s sent %q, want last %q", c.args, sent, c.want)
		}
	}
}

// Against a panel that does not return tile_ingress, domain set leaves the
// key out (an older panel refuses unknown fields); the flag still sends it.
func TestDomainSetOmitsTileIngressForOlderPanel(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		sent = append(sent, string(b))
		if req.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[{"id":"d1","host":"a.io","path":"","container_port":0,"https":true,"force_https":true,"redirect_to":""}]`)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	at := " --stack shop --env dev --tile api"
	for _, c := range []struct{ args, want string }{
		{"tile domain set a.io --path /x" + at, `{"force_https":true,"host":"a.io","https":true,"path":"/x","port":0,"redirect_to":""}`},
		{"tile domain set a.io --tile-ingress direct" + at, `{"force_https":true,"host":"a.io","https":true,"path":"","port":0,"redirect_to":"","tile_ingress":"direct"}`},
	} {
		sent = nil
		if code, _, errw := cli(t, strings.Fields(c.args)...); code != 0 {
			t.Fatalf("%s = %d %s", c.args, code, errw)
		}
		if got := sent[len(sent)-1]; got != c.want {
			t.Errorf("%s sent %s, want %s", c.args, got, c.want)
		}
	}
}
