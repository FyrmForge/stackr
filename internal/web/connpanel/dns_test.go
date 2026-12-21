package connpanel

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/service"
	ui "github.com/FyrmForge/stackr/internal/ui/dns"
)

// A record the last sync found off the zone reads not live, with why.
func TestRecordsNotLive(t *testing.T) {
	rs := service.CustomRecords{Source: "managed by acme.dev", Records: []service.CustomRecord{
		{ID: "1", Host: "acme.dev", Type: "MX", Value: "10 mx.example.net", NotLive: "This domain uses Namecheap mail forwarding. Switch Mail Settings to Custom MX first."},
		{ID: "2", Host: "acme.dev", Type: "TXT", Value: "v=1", Written: true},
	}}
	var b strings.Builder
	if err := ui.Records(Records(rs, "acme.dev", "/add", "/rm", "#t")).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(b.String(), "Not live: this domain uses Namecheap mail forwarding."); n != 1 {
		t.Errorf("not live shown %d times:\n%s", n, b.String())
	}
}

// A fact's link goes out only when it is https; its text is escaped.
func TestFactsOf(t *testing.T) {
	var d service.DNSDomain
	if err := json.Unmarshal([]byte(`[
{"label":"SSL mode","value":"<b>Flexible</b>","warning":"w","link_label":"Open","link_url":"https://dash.example.com/x"},
{"label":"A","value":"1","link_label":"Bad","link_url":"javascript:alert(1)"},
{"label":"B","value":"2","link_label":"Plain","link_url":"http://example.com"}]`), &d.Facts); err != nil {
		t.Fatal(err)
	}
	rows := factsOf(d)
	if rows[0].Link == "" || rows[1].Link != "" || rows[2].Link != "" {
		t.Fatalf("links = %+v", rows)
	}
	var b strings.Builder
	if err := ui.Domains(ui.DomainsView{ID: "c", Rows: []ui.DomainRow{{Name: "a.dev", State: "managed", Facts: rows}}}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if strings.Contains(out, "<b>Flexible") || !strings.Contains(out, `rel="noopener noreferrer"`) || strings.Contains(out, "javascript:") {
		t.Errorf("rendered:\n%s", out)
	}
}

// A refused save of the default tile ingress draws the editor open on what
// was picked, "direct" included, where the editor names direct "".
func TestIngressOfKeepsThePickedDirect(t *testing.T) {
	d := service.DNSDomain{Name: "acme.dev", TileIngress: "proxy"}
	in := reflect.MakeSlice(reflect.TypeOf(d.Ingresses), 1, 1) // the offer's type is the service's own
	in.Index(0).FieldByName("Name").SetString("proxy")
	reflect.ValueOf(&d.Ingresses).Elem().Set(in)
	for _, tc := range []struct{ posted, want string }{{"direct", ""}, {"proxy", "proxy"}} {
		req := httptest.NewRequest("POST", "/x/tile-ingress", strings.NewReader(url.Values{"domain": {"acme.dev"}, "ingress": {tc.posted}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		c := echo.NewContext(req, httptest.NewRecorder())
		v := ingressOf(c, d, "/x/tile-ingress", true)
		if !v.Open || v.Picked != tc.want {
			t.Errorf("posted %s: open %v, picked %q, want %q", tc.posted, v.Open, v.Picked, tc.want)
		}
	}
}

func TestDNSForwardingView(t *testing.T) {
	var b strings.Builder
	if err := ui.Domains(ui.DomainsView{ID: "c", Plan: &ui.PlanView{Domain: "acme.dev", Conflicts: []ui.PlanWrite{{Host: "acme.dev", Type: "URL", Value: "https://www.acme.dev/"}}}}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "DNS conflicts") || !strings.Contains(b.String(), "https://www.acme.dev/") {
		t.Fatal(b.String())
	}
}
