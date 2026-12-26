package tile

import (
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"

	"github.com/FyrmForge/stackr/internal/ui/access"
	c "github.com/FyrmForge/stackr/internal/ui/components"
)

// Lists that change under the viewer poll themselves: jobs and runs every
// 2s while one moves and every 5s when idle; the access, domains and image
// regions swap just themselves; those three do not poll in a view drawn
// without a stream.
func TestLivePolls(t *testing.T) {
	render := func(c templ.Component) string {
		var b strings.Builder
		if err := c.Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	v := View{Base: "/o/s/e/-/tiles/api", Kind: "cron", Live: "/o/s/e/-/tiles/api/live"}
	for name, tc := range map[string]struct {
		html string
		want []string
	}{
		"jobs idle":  {render(Jobs(v, JobsView{Poll: "/jobs"})), []string{`hx-get="/jobs"`, `every 5s`}},
		"jobs fast":  {render(Jobs(v, JobsView{Poll: "/jobs", Fast: true})), []string{`every 2s`}},
		"runs idle":  {render(Runs(v, RunsView{Poll: "/runs"})), []string{`hx-get="/runs"`, `every 5s`}},
		"runs fast":  {render(Runs(v, RunsView{Poll: "/runs", Fast: true})), []string{`every 2s`}},
		"logs empty": {render(Logs(v, LogsView{})), []string{`every 3s`, `/tiles/api?tab=logs`}},
		"domains":    {render(domainList(v, DomainsView{})), []string{`id="live-domains"`, `hx-select="#live-domains"`, `data-poll-guard="region rows dirty-drawer"`}},
		"image":      {render(image(v, ImageView{})), []string{`id="live-image"`, `hx-select="#live-image"`}},
		"access":     {render(Access(v, AccessView{})), []string{`id="live-bindings"`, `hx-select="#live-bindings"`}},
	} {
		for _, w := range tc.want {
			if !strings.Contains(tc.html, w) {
				t.Errorf("%s lacks %q:\n%s", name, w, tc.html)
			}
		}
	}
	v.Live = ""
	for name, html := range map[string]string{
		"domains": render(domainList(v, DomainsView{})), "image": render(image(v, ImageView{})),
		"bindings": render(Access(v, AccessView{})),
	} {
		if strings.Contains(html, "hx-trigger") {
			t.Errorf("%s polls without a stream", name)
		}
	}
}

// The Status tab's regions are the same markup in the page and in the
// stream, and the header buttons ride their own stream.
func TestStatusRegions(t *testing.T) {
	render := func(c templ.Component) string {
		var b strings.Builder
		if err := c.Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	v := View{Base: "/o/s/e/-/tiles/api", Kind: "service", Tab: "status", Live: "/o/s/e/-/tiles/api/live"}
	s := StatusView{Word: "running", Replicas: []ReplicaView{{Name: "api-1", State: "running"}}}
	page := render(Status(v, s))
	for _, region := range []string{"status", "lastjob", "urls", "access"} {
		if !strings.Contains(page, `sse-swap="`+region+`"`) {
			t.Errorf("no %s region", region)
		}
	}
	if m := render(LiveStatus(v, s)); !strings.Contains(page, m) || !strings.Contains(m, "api-1") {
		t.Errorf("the status region differs between the page and the stream: %q", m)
	}
	if head := render(actions(v)); !strings.Contains(head, `sse-swap="actions"`) || !strings.Contains(head, "Restart") || strings.Contains(head, "sse-connect") {
		t.Errorf("header actions are not live, or open a stream of their own:\n%s", head)
	}
	// the whole drawer holds one connection, the header's and the tab's regions share it
	if d := render(Drawer(v, Status(v, s))); strings.Count(d, "sse-connect=") != 1 || !strings.Contains(d, `sse-connect="/o/s/e/-/tiles/api/live?tab=status"`) {
		t.Errorf("the drawer does not hold exactly one stream:\n%s", d)
	}
	v.Tab = "terminal"
	if strings.Contains(render(Drawer(v, Status(v, s))), "sse-connect") {
		t.Error("the Terminal tab opens a stream")
	}
}

// The Access line names the domains only when there are some; Files stays
// out of the form (and its Keys) without a config repo or files lines.
func TestAccessAndFilesFact(t *testing.T) {
	var b strings.Builder
	if err := LiveAccess(StatusView{Port: "80"}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "container port") || strings.Contains(b.String(), "proxied") {
		t.Errorf("no domains: %s", b.String())
	}
	b.Reset()
	if err := LiveAccess(StatusView{Port: "80", URLs: []DomainRow{{}}}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "proxied via domains above") {
		t.Errorf("domains: %s", b.String())
	}
	for _, tc := range []struct {
		s    SettingsView
		keys string
	}{
		{SettingsView{Vals: map[string]string{"files": "", "volumes": ""}}, "volumes"},
		{SettingsView{Vals: map[string]string{"files": "", "volumes": ""}, ConfigRepo: true}, "files volumes"},
		{SettingsView{Vals: map[string]string{"files": "a:/b", "volumes": ""}}, "files volumes"},
	} {
		if got := tc.s.Keys(storageKeys...); got != tc.keys {
			t.Errorf("Keys = %q, want %q", got, tc.keys)
		}
	}
}

// A published port and its grant are one row; other perms stay.
func TestPortRows(t *testing.T) {
	perms := []access.Perm{
		{Kind: access.KindPort, Detail: "53/udp", Waiting: true},
		{Kind: access.KindFolder, Detail: "/x"},
	}
	rows, rest := PortRows([]string{"53:53/udp"}, perms)
	if len(rows) != 1 || rows[0].Map != "53 to 53" || rows[0].Proto != "udp" || rows[0].Grant == nil || !rows[0].Grant.Waiting {
		t.Errorf("rows: %+v", rows)
	}
	if len(rest) != 1 || rest[0].Kind != access.KindFolder {
		t.Errorf("rest: %+v", rest)
	}
}

// Two src: lines (the old and the new hash) read as one approved row.
func TestPortRowsOneSourceRow(t *testing.T) {
	perms := []access.Perm{access.Parse("web src:aaa"), access.Parse("web src:bbb")}
	if _, rest := PortRows(nil, perms); len(rest) != 1 {
		t.Fatalf("rest = %+v", rest)
	}
}

// A domain row says "applying" until its push lands and shows why a push
// failed; a settled row says neither.
func TestDomainRowApplyState(t *testing.T) {
	render := func(r DomainRow) string {
		var b strings.Builder
		v := View{Base: "/o/s/e/-/tiles/api", Kind: "service", Live: "/live"}
		if err := domainRowsList(v, DomainsView{Rows: []DomainRow{r}}).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if h := render(DomainRow{ID: "d1", Host: "a.io", Port: "80", Applying: true}); !strings.Contains(h, "applying") || strings.Contains(h, "failed") {
		t.Errorf("applying row:\n%s", h)
	}
	if h := render(DomainRow{ID: "d1", Host: "a.io", Port: "80", ApplyErr: "Proxy update failed on edge-1."}); !strings.Contains(h, "failed") || !strings.Contains(h, "Proxy update failed on edge-1.") || strings.Contains(h, "applying") {
		t.Errorf("failed row:\n%s", h)
	}
	if h := render(DomainRow{ID: "d1", Host: "a.io", Port: "80"}); strings.Contains(h, "applying") || strings.Contains(h, "failed") {
		t.Errorf("settled row:\n%s", h)
	}
}

// A name that is closed for Tailscale shows no certificate line: none comes.
func TestBlockedDomainRowShowsNoCertificate(t *testing.T) {
	render := func(in *TileIngressView) string {
		var b strings.Builder
		v := View{Base: "/o/s/e/-/tiles/api", Kind: "service", Live: "/live"}
		r := DomainRow{ID: "d1", Host: "a.io", Port: "80", HTTPS: true, Ingress: in, Cert: c.CertView{Status: "waiting", Recheck: "/x"}}
		if err := domainRowsList(v, DomainsView{Rows: []DomainRow{r}}).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if h := render(&TileIngressView{Picked: "tailscale", Private: true, Blocked: "Tailscale needs a name under a domain stackr manages."}); strings.Contains(h, "certificate") || strings.Contains(h, "Check again now") {
		t.Errorf("closed row talks of a certificate:\n%s", h)
	}
	if h := render(nil); !strings.Contains(h, "Waiting for a certificate.") {
		t.Errorf("open row lost its certificate line")
	}
}
